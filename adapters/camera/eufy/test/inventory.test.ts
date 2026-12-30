import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test, type TestContext } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { SessionExpiredError, type EufyMega } from '@mega-yfue/eufy-sdk'
import { preparePulls } from '../src/inventory.ts'
import { stationClient } from '../src/live.ts'
import type { Trace } from '../src/trace.ts'

const minute = 60_000
const account = { name: 'fixture', country: 'US', stateDir: '', encryptionKeyFile: '' }

function fixture(t: TestContext) {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: 1_800_000_000_000 })
  const parent = new AbortController()
  t.after(() => parent.abort())
  const openudid = '0011223344556677'
  const state = {
    openudid, devices: { yard: 'camera', gate: 'other' },
    session: { cloud: {
      userId: 'fixture', accountUserId: 'fixture', authToken: 'fixture', region: 'us-pr', countryCode: 'US',
      openudid, shareKey: '00'.repeat(16), keyIdent: 'fixture', tokenExpiresAt: 0, savedAt: 1,
    } },
  }
  const clients: EufyMega[] = []
  const scans: number[] = [], closed: number[] = [], opened: [number, string][] = []
  const cloud = { scan: async () => ['camera', 'other'] }
  const calls = preparePulls(account, { state, async save() { assert.fail() }, async close() {} },
    { signal: parent.signal, expired: error => parent.abort(error) }, (account, vault) => {
      const client = stationClient(account, vault)
      const id = clients.push(client)
      Object.assign(Reflect.get(client, 'mega'), {
        async post(_: string, path: string) {
          if (!path.endsWith('/get_devs_list')) return {}
          scans.push(id)
          const devices = (await cloud.scan()).map(device_sn => ({
            device_sn, device_model: 'T8160', category: 'eufy_security', p2p_did: 'fixture',
          }))
          return { devices }
        },
      })
      Object.assign(client, {
        getParamsOnRefresh() { assert.fail('P2P inventory read') },
        async connectStation() { assert.fail('unexpected station connection') },
        async getDevice(sn: string) {
          opened.push([id, sn])
          return { camera: () => ({ live: () => Object.assign(new EventEmitter(), { stop() {} }) }) }
        },
        async disconnect() { closed.push(id) },
      })
      return client
    })
  function pull(serial = 'camera', trace?: Trace) {
    const ctrl = new AbortController()
    const done = calls.stream(serial, ctrl.signal, () => assert.fail(), trace)
    return { done, stop: () => ctrl.abort() }
  }
  async function tick(ms = 0) {
    await setImmediate()
    t.mock.timers.tick(ms)
    await setImmediate()
  }
  return { ...calls, parent, clients, state, cloud, opened, closed, scans, pull, tick }
}

test('one cloud-only warmup per account, no inline discovery on a ready pull, independent refill', async t => {
  const f = fixture(t)
  f.start()
  f.start()
  await setImmediate()
  assert.deepEqual(f.scans, [1])
  assert.deepEqual(f.opened, [])
  const stages: string[] = []
  const first = f.pull('camera', stage => stages.push(stage))
  await setImmediate()
  assert.deepEqual(f.opened, [[1, 'camera']])
  assert.deepEqual(stages, ['warm', 'inventory-ready', 'live-request'])
  assert.deepEqual(f.scans, [1])
  await f.tick()
  assert.deepEqual(f.scans, [1, 2])
  const second = f.pull('other')
  await setImmediate()
  assert.deepEqual(f.opened, [[1, 'camera'], [2, 'other']])
  first.stop()
  await f.tick()
  await first.done
  assert.deepEqual(f.closed, [1])
  second.stop()
  await f.tick()
  await second.done
  f.parent.abort()
  await f.tick(20 * minute)
  assert.deepEqual(f.closed, [1, 2, 3])
  assert.deepEqual(f.scans, [1, 2, 3])
})

test('a cold wake takes the in-flight scan, cancellation cannot start late media', async t => {
  const f = fixture(t)
  const waiting = Promise.withResolvers<string[]>()
  f.cloud.scan = () => waiting.promise
  f.start()
  const stages: string[] = []
  const first = f.pull('camera', stage => stages.push(stage))
  const second = f.pull('other')
  await setImmediate()
  assert.deepEqual(f.scans, [1, 2])
  assert.deepEqual(stages, ['cold'])
  first.stop()
  await f.tick()
  await first.done
  waiting.resolve(['camera', 'other'])
  await setImmediate()
  assert.deepEqual(f.opened, [[2, 'other']])
  second.stop()
  await f.tick()
  await second.done
})

test('idle refresh replaces the old allowlist and never falls back after a failed house query', async t => {
  const f = fixture(t)
  f.start()
  await setImmediate()
  f.cloud.scan = async () => { throw new Error('unavailable') }
  await f.tick(10 * minute)
  assert.deepEqual(f.closed, [1, 2])
  f.cloud.scan = async () => ['other']
  await f.tick(minute)
  assert.deepEqual(f.scans, [1, 2, 3])
  const denied = assert.rejects(f.pull().done)
  await f.tick()
  await denied
  assert.deepEqual(f.opened, [])
})

test('a changed session, expired token or changed mapping cannot use a prepared grant', async t => {
  const f = fixture(t)
  f.start()
  await setImmediate()
  f.state.session = structuredClone(f.state.session)
  const fresh = f.pull()
  await setImmediate()
  assert.deepEqual(f.opened, [[2, 'camera']])
  fresh.stop()
  await f.tick()
  await fresh.done
  f.state.devices.yard = 'replaced'
  const denied = assert.rejects(f.pull().done)
  await f.tick()
  await denied
  f.state.session.cloud.tokenExpiresAt = Date.now() / 1000
  await assert.rejects(f.pull('other').done)
  assert.deepEqual(f.opened, [[2, 'camera']])
})

test('station authorization rejection invalidates any prepared successor', async t => {
  const f = fixture(t)
  f.start()
  await setImmediate()
  const first = f.pull()
  await f.tick()
  f.clients[0].emit('sessionExpired', new SessionExpiredError('denied'))
  assert.deepEqual(f.closed, [2])
  f.cloud.scan = async () => { throw new SessionExpiredError('denied') }
  const denied = assert.rejects(f.pull('other').done)
  first.stop()
  await f.tick()
  await Promise.all([first.done, denied])
  assert.deepEqual(f.opened, [[1, 'camera']])
})

test('one cloud expiry revokes concurrent wakes before either can reach a camera', async t => {
  const f = fixture(t)
  const waiting = Promise.withResolvers<string[]>()
  f.cloud.scan = () => waiting.promise
  f.start()
  const first = assert.rejects(f.pull().done)
  const second = assert.rejects(f.pull('other').done)
  await setImmediate()
  assert.deepEqual(f.scans, [1, 2])
  const rejection = new SessionExpiredError('rejected', { retryAfterMs: 30_000 })
  waiting.reject(rejection)
  await f.tick()
  await Promise.all([first, second])
  assert.equal(f.parent.signal.reason, rejection)
  assert.deepEqual(f.opened, [])
  await f.tick(10 * minute)
  assert.deepEqual(f.scans, [1, 2])
})

test('fractional token expiry schedules one invalidation at the first invalid SDK second', async t => {
  const f = fixture(t)
  f.state.session.cloud.tokenExpiresAt = Date.now() / 1000 + 300.25
  f.start()
  await f.tick(999)
  assert.deepEqual(f.scans, [1])
  assert.ok(!f.parent.signal.aborted)
  await f.tick(1)
  assert.ok(f.parent.signal.aborted)
  assert.deepEqual(f.closed, [1])
  assert.deepEqual(f.scans, [1])
})
