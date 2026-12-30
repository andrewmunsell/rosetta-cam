import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { SessionExpiredError, type EufyMega, type P2PFrame } from '@mega-yfue/eufy-sdk'
import { stationClient } from '../src/live.ts'
import { viewerCount, Viewers } from '../src/viewers.ts'
import type { Vault } from '../src/state.ts'

const yard = 'T8160yard'
const other = 'T8160other'
const base = 'T8030home'
const account = { name: 'test', country: 'US', stateDir: '', encryptionKeyFile: '' }
const frame = (num: unknown) => ({
  stationSn: base, channel: 1, commandId: 1351, dataType: 2, json: { cmd: 6246, payload: { num } },
})

test('only a camera viewer count is a trigger', () => {
  for (const n of [0, 1, 2, 3]) assert.equal(viewerCount(frame(n)), n)
  for (const n of [-1, 0.5, 256, Infinity, null, true, '1', {}, undefined]) {
    assert.equal(viewerCount(frame(n)), undefined)
  }
  for (const patch of [
    { commandId: 1032 }, { commandId: 1400 }, { dataType: 1 }, { json: undefined },
    { json: { cmd: 6246 } }, { json: { cmd: 1307, payload: { num: 1 } } },
  ]) assert.equal(viewerCount({ ...frame(1), ...patch }), undefined)
})

test('a parallel pull cannot count itself or keep the camera awake', async () => {
  const edges: boolean[] = []
  const v = new Viewers([yard], (_, active) => edges.push(active))
  const ctrl = new AbortController()
  v.count(yard, 1)
  v.health(yard, true)
  v.health(other, true)
  v.count(other, 1)
  assert.deepEqual(edges, [])
  v.count(yard, 1)
  await v.track(async () => {
    for (const n of [2, 2, 3, 2]) v.count(yard, n)
    assert.deepEqual(edges, [true])
    v.count(yard, 1)
    assert.deepEqual(edges, [true, false])
  })(yard, ctrl.signal, () => {})
  v.count(yard, 1) // late duplicate during teardown
  v.count(yard, 0)
  assert.deepEqual(edges, [true, false])
  // A new app view just after the station confirmed zero is valid.
  v.count(yard, 1)
  v.count(yard, 0)
  assert.deepEqual(edges, [true, false, true, false])
})

test('motion-only pulls cannot create external demand, even after errors', async () => {
  const edges: boolean[] = []
  const v = new Viewers([yard], (_, active) => edges.push(active))
  v.health(yard, true)
  const request = v.track(async () => {
    v.count(yard, 1)
    assert.deepEqual(edges, [])
    v.count(yard, 2) // app joins a motion stream
    v.count(yard, 1)
    throw new Error('interrupted')
  })
  await assert.rejects(request(yard, new AbortController().signal, () => {}))
  v.count(yard, 1)
  v.count(yard, 0)
  assert.deepEqual(edges, [true, false])
  v.health(yard, false)
  v.count(yard, 1)
  v.health(yard, true)
  assert.deepEqual(edges, [true, false])
})

test('a short snapshot pull and its late viewer count never create external demand', async () => {
  const edges: boolean[] = []
  const v = new Viewers([yard], (_, active) => edges.push(active))
  v.health(yard, true)
  const ctrl = new AbortController()
  await v.track(async () => {
    v.count(yard, 1)
    ctrl.abort()
  })(yard, ctrl.signal, () => {})
  v.count(yard, 1)
  v.count(yard, 0)
  assert.deepEqual(edges, [])
  v.count(yard, 1)
  assert.deepEqual(edges, [true])
})

test('one control session per paired HomeBase, scoped by channel and withdrawn on loss', async () => {
  const ctrl = new AbortController()
  const events = new EventEmitter()
  const sessions: string[] = []
  let closed = false
  const camera = (sn: string, channel: number, stationSn = base) => ({ sn, channel, stationSn, deviceClass: 'camera' })
  const devices = [
    camera(yard, 1), camera(other, 2), camera('unselected', 3), camera('ambiguous', 4),
    { ...camera('sensor', 5), deviceClass: 'sensor' }, camera('reserved', 255),
    camera('standalone', 0, 'standalone'), camera('missing', 1, 'absent'),
    camera('rtc-camera', 1, 'rtc'), camera('no-route', 1, 'no-p2p'),
  ]
  const hubs = [
    { sn: base, deviceClass: 'homebase', p2pDid: 'fixture' },
    { sn: 'rtc', deviceClass: 'homebase', p2pDid: 'fixture' },
    { sn: 'no-p2p', deviceClass: 'homebase' },
  ]
  const create = () => Object.assign(events, {
    loggedIn: true,
    rtcRouteFor: (sn: string) => sn === 'rtc' ? {} : undefined,
    registry: {
      lastRefreshPartial: false,
      getDevices: async (readParams: boolean) => readParams ? [] : [...devices, ...hubs],
      serialForFrame: (sn: string, ch: number) => ch === 4 ? undefined :
        devices.find(d => d.stationSn === sn && d.channel === ch)?.sn,
    },
    getP2pSessions: () => new Map(),
    async connectStation(sn: string) { sessions.push(sn) },
    async disconnect() { closed = true },
  }) as unknown as EufyMega
  const selected = devices.map(d => d.sn).filter(sn => sn !== 'unselected')
  const edges: [string, boolean][] = []
  const v = new Viewers(selected, (sn, active) => edges.push([sn, active]))
  for (const sn of selected) v.health(sn, true)
  const watching = v.watch(account, {} as Vault, ctrl.signal, create)
  try {
    await setImmediate()
    assert.deepEqual(sessions, [base])
    events.emit('p2p', { ...frame(1), stationSn: 'T8030other' })
    for (const channel of [0, 3, 4, 5, 255]) events.emit('p2p', { ...frame(1), channel })
    assert.deepEqual(edges, [])
    events.emit('p2p', { ...frame(1), channel: 2 })
    events.emit('p2pClose', 'T8030other')
    assert.deepEqual(edges, [[other, true]])
    events.emit('p2pClose', base)
    assert.deepEqual(edges, [[other, true], [other, false]])
  } finally {
    ctrl.abort()
    await watching
  }
  assert.equal(closed, true)
})

test('viewer inventory, station connection and SDK events forward confirmed session expiry', async () => {
  for (const source of ['inventory', 'station', 'event']) {
    const ctrl = new AbortController()
    const events = new EventEmitter()
    const expiry = new SessionExpiredError('expired')
    const create = () => Object.assign(events, {
      loggedIn: true,
      rtcRouteFor: () => undefined,
      registry: {
        lastRefreshPartial: false,
        async getDevices() {
          if (source === 'inventory') throw expiry
          return [
            { sn: yard, stationSn: base, channel: 1, deviceClass: 'camera' },
            { sn: base, deviceClass: 'homebase', p2pDid: 'fixture' },
          ]
        },
        serialForFrame: () => yard,
      },
      getP2pSessions: () => new Map(),
      async connectStation() {
        if (source === 'station') throw expiry
        events.emit('sessionExpired', expiry)
      },
      async disconnect() {},
    }) as unknown as EufyMega
    const errors: Error[] = []
    const watching = new Viewers([yard], () => {}).watch(account, {} as Vault, ctrl.signal, create, error => {
      errors.push(error)
      ctrl.abort()
    })
    await setImmediate()
    ctrl.abort()
    await watching
    events.emit('sessionExpired', expiry)
    assert.deepEqual(errors, [expiry], source)
  }
})

test('revoking a session does not wait for an uninterruptible viewer inventory request', async () => {
  const ctrl = new AbortController()
  const pending = Promise.withResolvers<never[]>()
  let closed = false
  const create = () => Object.assign(new EventEmitter(), {
    loggedIn: true,
    registry: { getDevices: () => pending.promise },
    async disconnect() { closed = true },
  }) as unknown as EufyMega
  const watching = new Viewers([yard], () => {}).watch(account, {} as Vault, ctrl.signal, create)
  ctrl.abort()
  await setImmediate()
  try {
    assert.equal(closed, true)
  } finally {
    pending.resolve([])
    await watching
  }
})

test('viewer routes recover from empty inventories and follow only current hub channels', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: 1_800_000_000_000 })
  const ctrl = new AbortController()
  const camera = (device_sn: string, station_sn: string, device_channel: number) => ({
    device_sn, station_sn, device_channel, device_model: 'T8160', category: 'eufy_security',
  })
  const hub = (device_sn: string) => ({ device_sn, device_model: 'T8030', category: 'eufy_security', p2p_did: 'fixture' })
  const stable = 'second-hub'
  let devices: Array<ReturnType<typeof camera> | ReturnType<typeof hub>> = []
  let scans = 0, partial = false
  const opens: string[] = [], closes: string[] = []
  const edges: [string, boolean][] = []
  const openudid = '0011223344556677'
  const vault: Vault = { state: {
    openudid, devices: {}, session: { cloud: {
      userId: 'fixture', accountUserId: 'fixture', authToken: 'fixture', region: 'us-pr', countryCode: 'US',
      openudid, shareKey: '00'.repeat(16), keyIdent: 'fixture', tokenExpiresAt: 0, savedAt: 1,
    } },
  }, async save() {}, async close() {} }

  // Retain the actual SDK registry, channel conflict detection and session
  // manager. A direct session.close() would trigger SDK reconnection.
  const clients: EufyMega[] = []
  function create() {
    const client = stationClient(account, vault)
    clients.push(client)
    Object.assign(Reflect.get(client, 'mega'), {
      async post(_: string, path: string) {
        if (partial && path.endsWith('/get_house_list')) throw new Error('house inventory unavailable')
        if (!path.endsWith('/get_devs_list')) return {}
        scans++
        return { devices }
      },
    })
    Object.assign(Reflect.get(client, 'p2p'), {
      makeSession(station: string) {
        return {
          isConnected: true,
          async connect() { opens.push(station) },
          async close() {
            closes.push(client.getP2pSessions().has(station) ? 'still registered' : station)
          },
        }
      },
    })
    return client
  }
  const send = (stationSn: string, channel: number) =>
    clients.at(-1)!.emit('p2p', { ...frame(1), stationSn, channel } as P2PFrame)
  const viewers = new Viewers([yard, other], (sn, active) => edges.push([sn, active]))
  viewers.health(yard, true)
  viewers.health(other, true)
  const watching = viewers.watch(account, vault, ctrl.signal, create)
  async function tick(ms = 600_000) {
    t.mock.timers.tick(ms)
    await setImmediate()
  }
  try {
    await setImmediate()
    await tick(30_000)
    assert.equal(scans, 1)
    assert.deepEqual(opens, [])
    devices = [hub(base), hub(stable), camera(yard, base, 1), camera(other, stable, 1)]
    await tick()
    assert.deepEqual(opens, [base, stable])
    send(base, 1)
    send(stable, 1)
    assert.deepEqual(edges, [[yard, true], [other, true]])
    edges.length = 0

    devices = [hub(base), hub(stable), camera('unselected', base, 1), camera(yard, base, 2), camera(other, stable, 1)]
    await tick()
    send(base, 1)
    send(base, 2)
    assert.deepEqual(edges, [[yard, false], [yard, true]])
    assert.deepEqual(closes, [])

    devices.push(camera('conflicting', base, 2))
    await tick()
    send(base, 2)
    assert.deepEqual(edges, [[yard, false], [yard, true], [yard, false]])
    assert.deepEqual(closes, [base])
    assert.deepEqual([...clients[0].getP2pSessions().keys()], [stable])

    devices = [hub(stable), camera(yard, stable, 3), camera(other, stable, 1)]
    await tick()
    send(stable, 3)
    assert.deepEqual(edges.at(-1), [yard, true])
    assert.deepEqual(opens, [base, stable])
    assert.deepEqual(closes, [base])

    // The SDK retains stale records on a partial refresh. Drop those
    // routes and wait for a complete inventory on a fresh client.
    partial = true
    await tick()
    assert.deepEqual(edges.slice(-2), [[other, false], [yard, false]])
    assert.deepEqual(closes, [base, stable])
    edges.length = 0
    send(stable, 3)
    assert.deepEqual(edges, [])
    partial = false
    await tick(30_000)
    assert.equal(clients.length, 2)
    assert.deepEqual(opens, [base, stable, stable])
    send(stable, 3)
    assert.deepEqual(edges, [[yard, true]])
  } finally {
    ctrl.abort()
    await watching
  }
  send(stable, 3)
  await tick()
  assert.deepEqual(edges, [[yard, true], [yard, false]])
  assert.deepEqual(closes, [base, stable, stable])
  assert.equal(scans, 7)
})
