import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { SharedLiveSource, type EufyMega, type LiveStreamConsumer, type P2PFrame } from '@mega-yfue/eufy-sdk'
import { cloudInventory, liveStream, releasePull, resolveCamera as resolve, stationClient, videoPackets } from '../src/live.ts'
import { Viewers } from '../src/viewers.ts'
import type { Vault } from '../src/state.ts'

const account = { name: 'test', country: 'US', stateDir: '', encryptionKeyFile: '' }
const vault: Vault = {
  state: { devices: { yard: 'camera' }, openudid: '0011223344556677', session: { cloud: {
    userId: 'fixture', accountUserId: 'fixture', authToken: 'token', region: 'us-pr', countryCode: 'US',
    openudid: '0011223344556677', shareKey: '00'.repeat(16), keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
  } } },
  async save() { assert.fail('live session must not overwrite the vault') },
  async close() {},
}

function nal(...bytes: number[]) {
  return Buffer.from([0, 0, 0, 1, ...bytes])
}

async function resolveCamera(client: EufyMega, serial: string, signal: AbortSignal) {
  return resolve(client, serial, signal, await cloudInventory(client, signal))
}

function packetTimes(samples: [arrival: number, stamp?: number][]) {
  const times: number[] = []
  let now = 0
  const send = videoPackets(({ ptsMs }) => {
    assert(ptsMs !== undefined)
    times.push(ptsMs)
  }, () => now)
  for (const [arrival, sourceTimestamp] of samples) {
    now = arrival
    send({ codec: 'h265', data: nal(38, 1, 0x80), sourceTimestamp })
  }
  return times
}

test('each pull starts at zero and preserves device cadence through bursty delivery', () => {
  const base = 1798574400000
  assert.deepEqual(packetTimes([
    [2500, base], [2800, base + 66], [2800, base + 133], [2801, base + 200],
  ]), [0, 66, 133, 200])
  assert.deepEqual(packetTimes([[8000, base + 300], [8001, base + 1300]]), [0, 1000])
})

test('device clock discontinuities use bounded arrival deltas and resume from the new epoch', () => {
  const base = 1798574400000
  assert.deepEqual(packetTimes([
    [100, base], [100, base], [130, base - 6000], [132, base - 5900],
    [140, base + 5000], [142, base + 5050], [5000], [5000], [5050.5],
  ]), [0, 1, 31, 131, 139, 189, 1189, 1190, 1240.5])
})

test('missing and malformed device stamps do not interpolate across the gap', () => {
  const base = 1798574400000
  for (const bad of [undefined, 0, -1, NaN, Infinity, base + 0.5, base / 1000, base * 1000, 2 ** 64]) {
    assert.deepEqual(packetTimes([
      [1, base], [10, bad], [14, bad === undefined ? undefined : bad + 50],
      [32, base + 200], [36, base + 300],
    ]), [0, 9, 13, 31, 131])
  }
})

test('only missing random access headers need a copy, without carrying stale sets across codecs', () => {
  const frames: Buffer[] = []
  const send = videoPackets(({ data }) => frames.push(data))
  const sps = nal(0x67, 0x42, 0x11, 0x12, 0x15)
  const pps = nal(0x68, 0xaa, 1)
  const idr = nal(0x65, 0x80)
  const full = Buffer.concat([sps, pps, idr])
  const delta = nal(0x41, 0x80)
  send({ codec: 'h264', data: full })
  send({ codec: 'h264', data: delta })
  send({ codec: 'h264', data: idr })
  assert.equal(frames[0], full)
  assert.equal(frames[1], delta)
  assert.deepEqual(frames[2], full)

  const vps = nal(64, 1, 2, 3, 4, 5)
  const a = nal(66, 1, 1, 1, 1, 1)
  const b = nal(68, 1, 2, 2)
  const key = nal(38, 1, 0x80)
  send({ codec: 'h265', data: Buffer.concat([vps, a, b, key]) })
  const updated = nal(68, 1, 3, 4)
  send({ codec: 'h265', data: Buffer.concat([updated, key]) })
  send({ codec: 'h265', data: key })
  assert.deepEqual(frames[5], Buffer.concat([vps, a, updated, key]))
  send({ codec: 'h264', data: idr })
  assert.equal(frames[6], idr)
  assert.throws(() => send({ codec: 'av1', data: idr }))
  assert.throws(() => send({ codec: 'h264', data: Buffer.concat([sps, Buffer.alloc(65536)]) }))
  assert.throws(() => send({ codec: 'h264', data: Buffer.concat(Array(257).fill(idr)) }))
})

// Exercise SDK 0.8's real registry refresh. Trap the callback that would
// initiate account-wide P2P reads, even with autoRealtime disabled.
test('only the requested serial can open live media, with no P2P inventory reads', async () => {
  const client = stationClient(account, vault)
  let refreshes = 0
  const opened: string[] = []
  const ctrl = new AbortController()
  const signal = ctrl.signal
  const devices = ['camera', 'other'].map(device_sn => ({
    device_sn, device_model: 'T8160', category: 'eufy_security', p2p_did: 'fixture',
  }))
  Object.assign(Reflect.get(client, 'mega'), {
    post: async (_: string, path: string) => path.endsWith('/get_devs_list') ? { devices } : {},
  })
  Object.assign(client, {
    getParamsOnRefresh() { refreshes++ },
    async getDevice(serial: string) {
      return { camera: () => ({ async live(opts: unknown) {
        opened.push(serial)
        assert.deepEqual(opts, { signal, powered: 'battery', lingerMs: 0, preBufferSeconds: 0 })
      } }) }
    },
  })
  try {
    await resolveCamera(client, 'camera', signal)
    await assert.rejects(resolveCamera(client, 'missing', signal))
    ctrl.abort()
    await assert.rejects(resolveCamera(client, 'other', signal))
    assert.deepEqual(opened, ['camera'])
    assert.equal(refreshes, 0)
  } finally {
    await client.disconnect()
  }
})

test('only confirmed mains power bypasses the SDK battery cutoff', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: 1_800_000_000_000 })
  for (const [name, tier, battery, supply, reported, ac, wired] of [
    ['sparse', 'wired', undefined, undefined, false, undefined, false],
    ['battery', 'battery', 'true', undefined, false, undefined, false],
    ['unreported mode', 'wired', 'true', '2', false, undefined, false],
    ['conflict', 'battery', 'false', undefined, false, undefined, false],
    ['mains', 'wired', 'false', undefined, false, undefined, true],
    ['wired supply', 'wired', 'true', '2', true, undefined, true],
    ['charger', 'wired', 'true', '5', true, undefined, true],
    ['unreported AC', 'wired', 'true', undefined, false, '3', false],
    ['AC', 'wired', 'true', undefined, true, '3', true],
  ] as const) {
    const camera = 'camera'
    const properties: Record<string, string | undefined> = {
      device_is_battery_device: battery, device_power_supply_mode: supply, power_source_mode: ac,
    }
    const stream = new class extends EventEmitter {
      start() { return this }
      stop() {}
    }()
    const client = stationClient(account, vault)
    Object.assign(Reflect.get(client, 'mega'), {
      async post(_: string, path: string) {
        return path.endsWith('/get_devs_list') ? { devices: [{ device_sn: camera, category: 'eufy_security',
          params: reported ? [{ param_type: ac ? 2111 : 6445, param_value: ac ?? supply }] : [] }] } : {}
      },
    })
    Object.assign(client, {
      powerTierOf(sn: string) { assert.equal(sn, camera); return tier },
      async getDevice() {
        return { thingValue: (key: string) => properties[key], camera: () => ({
          live: (opts: { powered: 'wired' | 'battery' }) =>
            new SharedLiveSource({ ...opts, makeStream: () => stream }).attach(),
        }) }
      },
    })
    const ctrl = new AbortController()
    const trace: string[] = []
    let closed = false
    const pull = liveStream(() => ({
      open: (sn, signal) => resolveCamera(client, sn, signal),
      async close() { closed = true; await client.disconnect() },
    }))
    const done = pull(camera, ctrl.signal, () => {}, stage => trace.push(stage))
    try {
      await setImmediate()
      stream.emit('video', { codec: 'h264', keyframe: true, data: nal(0x65, 0x80) })
      t.mock.timers.tick(45_000)
      assert.equal(trace.includes('battery-budget'), !wired, name)
      t.mock.timers.tick(10_000)
      await setImmediate()
      assert.equal(closed, !wired, name)
    } finally {
      ctrl.abort()
      await done
      t.mock.timers.tick(1)
    }
  }
})

const yard = 'T8160fixture'

// Keep the real 0.8.0 registry, route selection, station manager and live
// session resolution. Substitute HTTP, the station socket and media bytes.
function homeBase(cameraModel = 'T8160', hubModel = 'T8030') {
  const client = stationClient(account, vault)
  const calls: string[] = []
  const cameraSn = cameraModel + 'fixture'
  const stationSn = hubModel + 'fixture'
  const devices = [
    { device_sn: cameraSn, device_model: cameraModel, category: 'eufy_security',
      p2p_did: 'fixture', station_sn: stationSn, device_channel: 1 },
    { device_sn: stationSn, device_model: hubModel, category: 'eufy_security', p2p_did: 'fixture' },
  ]
  Object.assign(Reflect.get(client, 'mega'), {
    async post(_: string, path: string) {
      if (path.endsWith('/get_devs_list')) return { devices }
      if (path.endsWith('/get_dsk_keys')) calls.push('key')
      return {}
    },
  })
  const station = Object.assign(new EventEmitter(), {
    isConnected: false, isClosed: false,
    async connect() { calls.push('connect') },
    async close() { calls.push('close') },
  })
  Object.assign(Reflect.get(client, 'p2p'), {
    makeSession(sn: string) { assert.equal(sn, stationSn); return station },
    buildLiveSource(_: unknown, session: unknown) {
      assert.equal(session, station)
      return { attach() { calls.push('live') } }
    },
  })
  return { client, station, calls, devices, cameraSn, stationSn }
}

// Exercise the actual SDK registry and station routing. Viewer-count
// messages are simulated, so this does not establish hardware support.
for (const [camera, base] of [['T8160', 'T8030'], ['T8110', 'T8010']]) {
  test(`viewer monitoring follows SDK routing for ${camera} on ${base}`, async () => {
    const { client, station, cameraSn, stationSn, calls } = homeBase(camera, base)
    const edges: [string, boolean][] = []
    const viewers = new Viewers([cameraSn], (sn, active) => edges.push([sn, active]))
    viewers.health(cameraSn, true)
    const ctrl = new AbortController()
    const watching = viewers.watch(account, vault, ctrl.signal, () => client)
    try {
      await setImmediate()
      assert.deepEqual(calls, ['key', 'connect'])
      station.isConnected = true
      station.emit('connect')
      for (const num of [1, 0]) {
        client.emit('p2p', { stationSn, channel: 1, commandId: 1351, dataType: 2,
          json: { cmd: 6246, payload: { num } } } as P2PFrame)
      }
      assert.deepEqual(edges, [[cameraSn, true], [cameraSn, false]])
    } finally {
      ctrl.abort()
      await watching
    }
    assert.deepEqual(calls, ['key', 'connect', 'close'])
  })
}

test('a partial inventory cannot establish an unambiguous viewer channel', async () => {
  const { client, calls, devices } = homeBase()
  Object.assign(Reflect.get(client, 'mega'), {
    async post(_: string, path: string) {
      if (path.endsWith('/get_house_list')) throw new Error('missing house list')
      return path.endsWith('/get_devs_list') ? { devices } : {}
    },
  })
  const ctrl = new AbortController()
  const watching = new Viewers([yard], () => {}).watch(account, vault, ctrl.signal, () => client)
  try {
    await setImmediate()
    assert.deepEqual(calls, [])
  } finally {
    ctrl.abort()
    await watching
  }
})

test('a granted HomeBase live pull starts on connect and reuses one station and key lookup', async () => {
  const { client, station, calls } = homeBase()
  try {
    const opening = resolveCamera(client, yard, new AbortController().signal)
    await setImmediate()
    assert.deepEqual(calls, ['key', 'connect'])
    assert.equal(station.listenerCount('connect'), 1)
    station.isConnected = true
    station.emit('connect')
    await setImmediate()
    assert.deepEqual(calls, ['key', 'connect', 'live'])
    await opening
    assert.equal(station.listenerCount('connect'), 0)
  } finally {
    await releasePull(client)
  }
  assert.deepEqual(calls, ['key', 'connect', 'live', 'close'])
})

test('a silent station, cancellation or an early close never starts live media', async t => {
  const timer = new AbortController()
  t.mock.method(AbortSignal, 'timeout', (ms: number) => {
    assert.equal(ms, 10_000)
    return timer.signal
  })
  for (const action of ['abort', 'close', 'timeout']) {
    const { client, station, calls } = homeBase()
    const ctrl = new AbortController()
    try {
      const opening = resolveCamera(client, yard, ctrl.signal)
      await setImmediate()
      assert.equal(station.listenerCount('connect'), 1)
      if (action === 'abort') ctrl.abort()
      else if (action === 'close') station.emit('close')
      else timer.abort()
      await assert.rejects(opening)
      assert.equal(station.listenerCount('connect'), 0)
      station.emit('connect')
    } finally {
      await releasePull(client)
    }
    assert.deepEqual(calls, ['key', 'connect', 'close'])
  }
})

test('the station deadline also bounds an uninterruptible key lookup', async t => {
  const { client, calls } = homeBase()
  const timer = new AbortController()
  const lookup = Promise.withResolvers<void>()
  t.mock.method(AbortSignal, 'timeout', () => timer.signal)
  Object.assign(client, { async connectStation() { await lookup.promise } })
  try {
    const opening = resolveCamera(client, yard, new AbortController().signal)
    await setImmediate()
    timer.abort()
    await assert.rejects(opening)
    lookup.resolve()
    await setImmediate()
    assert.deepEqual(calls, [])
  } finally {
    await releasePull(client)
  }
})

test('RTC, unconfirmed and ambiguous routes keep the SDK live path without opening a P2P station', async () => {
  for (const route of ['rtc', 'unknown', 'ambiguous', 'missing']) {
    const { client, devices, calls } = homeBase()
    if (route === 'rtc') Object.assign(client, {
      rtcRouteFor(sn: string, send: string) { assert.equal(sn, yard); assert.equal(send, 'live'); return {} },
    })
    if (route === 'unknown') Object.assign(client, { rtcRouteFor: undefined })
    if (route === 'ambiguous') devices.push({ ...devices[0], device_sn: 'T8160other' })
    if (route === 'missing') devices.shift()
    Object.assign(client, {
      async connectStation() { assert.fail('unexpected P2P connect') },
      async getDevice() { return { camera: () => ({ live: () => calls.push('live') }) } },
    })
    try {
      const opening = resolveCamera(client, yard, new AbortController().signal)
      if (route === 'missing') await assert.rejects(opening)
      else await opening
      assert.deepEqual(calls, route === 'missing' ? [] : ['live'])
    } finally {
      await client.disconnect()
    }
  }
})

test('drain the SDK zero-linger stop and retire any delayed station reconnect', async () => {
  const calls: string[] = []
  const client = Object.assign(new EventEmitter(), {
    async disconnect() { calls.push('disconnect') },
  })
  setTimeout(() => {
    // The SDK dispatches the stop on its serialized command queue.
    queueMicrotask(() => calls.push('stop'))
  }, 0)
  await releasePull(client)
  assert.deepEqual(calls, ['stop', 'disconnect'])
  client.emit('p2pConnect', 'late')
  assert.deepEqual(calls, ['stop', 'disconnect', 'disconnect'])
})

test('only a clean upstream end after video completes a pull, and every exit releases the station', async () => {
  for (const { action, reason, video, retry } of [
    { action: 'abort', reason: 'local', video: false, retry: false },
    { action: 'abort', reason: 'local', video: true, retry: false },
    { action: 'error', video: true, retry: true },
    { action: 'av1', video: true, retry: true },
    { reason: 'peer-closed', video: false, retry: true },
    { reason: 'peer-closed', video: true, retry: false },
    { reason: 'timed-out', video: true, retry: true },
    { reason: 'local', video: true, retry: true },
    { video: false, retry: true },
    { video: true, retry: false },
  ]) {
    const ctrl = new AbortController()
    const events = new EventEmitter()
    let opens = 0, stops = 0, closes = 0, frames = 0
    const stream = liveStream(() => ({
      async open(sn, signal) {
        assert.equal(sn, 'camera')
        assert.equal(signal, ctrl.signal)
        opens++
        return Object.assign(events, { stop() { stops++ } }) as unknown as LiveStreamConsumer
      },
      async close() { closes++ },
    }))
    assert.equal(opens, 0)
    const task = stream('camera', ctrl.signal, () => { frames++ })
    await setImmediate()
    if (video) events.emit('video', { codec: 'h264', data: nal(0x65, 0x80) })
    if (action === 'abort') ctrl.abort()
    else if (action === 'error') events.emit('error', new Error('fixture'))
    else if (action === 'av1') events.emit('video', { codec: 'av1', data: Buffer.alloc(4) })
    events.emit('stop', reason)
    if (retry) await assert.rejects(task)
    else await task
    assert.deepEqual([opens, frames, stops, closes], [1, Number(video), 1, 1])
  }
})

test('abort during startup disconnects immediately and stops a late consumer', async () => {
  const ctrl = new AbortController()
  const opening = Promise.withResolvers<LiveStreamConsumer>()
  let closed = 0, stopped = 0
  const stream = liveStream(() => ({
    open: () => opening.promise,
    async close() { closed++ },
  }))
  const task = stream('camera', ctrl.signal, () => assert.fail('frame after stop'))
  ctrl.abort()
  await task
  assert.equal(closed, 1)
  opening.resolve({ stop() { stopped++ } } as LiveStreamConsumer)
  await setImmediate()
  assert.equal(stopped, 1)
})
