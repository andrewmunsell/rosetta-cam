import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { EufyMega, MemorySessionStore, type LiveStreamConsumer } from '@mega-yfue/eufy-sdk'
import { liveStream, releasePull, resolveCamera, videoPackets } from '../src/live.ts'
import type { Vault } from '../src/state.ts'

const account = { name: 'test', country: 'US', stateDir: '', encryptionKeyFile: '' }
const vault: Vault = {
  state: { devices: { yard: 'camera' }, openudid: 'fixture' },
  async save() { assert.fail('live session must not overwrite the vault') },
  async close() {},
}

function nal(...bytes: number[]) {
  return Buffer.from([0, 0, 0, 1, ...bytes])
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
  const store = new MemorySessionStore()
  store.save({
    userId: 'fixture', accountUserId: 'fixture', authToken: 'token', region: 'us-pr', countryCode: 'US',
    openudid: '0011223344556677', shareKey: '00'.repeat(16), keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
  })
  const client = new EufyMega({ email: '', password: '', store, autoRealtime: false })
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
    const stream = liveStream(account, vault, () => ({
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
  const stream = liveStream(account, vault, () => ({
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
