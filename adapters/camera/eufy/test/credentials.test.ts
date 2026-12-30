import assert from 'node:assert/strict'
import { randomBytes } from 'node:crypto'
import { EventEmitter } from 'node:events'
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test, { type TestContext } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { MegaHttpClient, PushClient, SessionExpiredError, type PersistedSession } from '@mega-yfue/eufy-sdk'
import { readCredentials } from '../../shared/credentials.mts'
import { preparePulls } from '../src/inventory.ts'
import { stationClient } from '../src/live.ts'
import { pair, PairingRequired, prepareAccount, watch, type SessionAccess, type Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'

const credentials = { email: 'user@example.org', password: '  preserve whitespace  ' }
const devices = { yard: 'camera-one', gate: 'camera-two' }
const aliases = Object.keys(devices)


async function fixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), 'rosetta-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const account = { name: 'home', country: 'US', stateDir: join(root, 'state'), encryptionKeyFile: join(root, 'key') }
  writeFileSync(account.encryptionKeyFile, randomBytes(32), { mode: 0o600 })
  const file = join(root, 'account.credentials.json')
  mkdirSync(join(root, '..version'))
  symlinkSync('..version', join(root, '..data'))
  symlinkSync('..data/login', file)
  const write = (data: unknown) => {
    const next = join(root, 'next')
    writeFileSync(next, typeof data === 'string' ? data : JSON.stringify(data), { mode: 0o440 })
    renameSync(next, join(root, '..version/login'))
  }
  write(credentials)
  const source = { credentialsFile: file, devicesFile: join(root, 'devices.json') }
  writeFileSync(source.devicesFile, JSON.stringify(devices))
  const vault = await openVault(account, true)
  t.after(() => vault.close())
  const calls: string[] = []
  const transport: Transport = {
    cloud(config) {
      const client = new MegaHttpClient(config)
      client.login = async () => {
        calls.push('login')
        assert.equal(config.email, credentials.email)
        assert.equal(config.password, credentials.password)
        const saved = {
          userId: 'user', accountUserId: 'user', authToken: 'token', region: 'us-pr' as const,
          countryCode: 'US', openudid: config.openudid!, shareKey: '00'.repeat(16),
          keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
        }
        config.store!.save(saved)
        return { status: 'ok', session: { ...saved, raw: {} } }
      }
      client.post = async <T>(service: string, path: string) => {
        assert.equal(config.email + config.password, '')
        calls.push(service)
        if (!path.endsWith('/get_devs_list')) return {} as T
        return { devices: ['camera-two', 'another', 'camera-one'].map(device_sn => ({
          device_sn, category: 'eufy_security', device_model: 'T8160', device_name: 'Same', parent_sn: 'base',
        })) } as T
      }
      return client
    },
    async register() {
      return { fid: 'fixture', androidId: '1', securityToken: 'token', fcmToken: 'fcm', createdAt: 1 }
    },
    push(creds) {
      const client = new PushClient(creds)
      client.connect = () => { client.emit('connect') }
      client.close = () => {}
      return client
    },
  }
  const controller = new AbortController()
  const prepare = (renew = false) => prepareAccount(account, vault, source, aliases, controller.signal, transport, renew)
  return { account, file, source, vault, calls, transport, prepare, write, controller }
}

test('projected file bootstraps by exact ID, reopens encrypted state and reuses session without login', async t => {
  const { account, source, vault, calls, transport, prepare, controller, write } = await fixture(t)
  assert.equal(await prepare(), false)
  assert.deepEqual(calls, ['login', 'house', 'house'])
  assert.deepEqual({ ...vault.state.devices }, devices)
  await vault.close()
  const db = readFileSync(join(account.stateDir, 'state.sqlite'))
  for (const secret of [...Object.values(credentials), ...Object.values(devices)]) assert.ok(!db.includes(secret))
  const reopened = await openVault(account, false)
  t.after(() => reopened.close())
  assert.ok(!JSON.stringify(reopened.state).includes(credentials.password))
  write({ ...credentials, password: 'rotated' })
  assert.ok(await prepareAccount(account, reopened, source, aliases, controller.signal, transport))
  await watch(account, reopened, controller.signal, () => controller.abort(), transport)
  assert.deepEqual(calls, ['login', 'house', 'house', 'push'])
})

test('shared file contract supports vendor-specific credential fields', async t => {
  const { account, file, write } = await fixture(t)
  write({ apiKey: 'example' })
  const request = readCredentials(file, account.stateDir, fields => ({ apiKey: fields.apiKey }))
  assert.deepEqual(request, { apiKey: 'example' })
})

test('invalid login files and unsafe paths fail before login without exposing input', async t => {
  const { calls, prepare, write, file, account } = await fixture(t)
  for (const data of ['broken private JSON', 'x'.repeat(65537), null, [], { email: 'name' },
    { ...credentials, token: 'private' }, { credentials, devices }, { ...credentials, devices }]) {
    write(data)
    await assert.rejects(prepare(), { message: 'credentials_invalid' })
  }
  rmSync(file)
  await assert.rejects(prepare(), { code: 'credentials_invalid' })
  const inside = join(account.stateDir, 'login')
  writeFileSync(inside, JSON.stringify(credentials))
  symlinkSync(inside, file)
  await assert.rejects(prepare(), { code: 'credentials_invalid' })
  assert.deepEqual(calls, [])
})

test('invalid or conflicting mappings fail before login', async t => {
  const { calls, prepare, source, account, vault, controller, transport } = await fixture(t)
  for (const data of [[], null, { yard: 'a' }, { ...devices, rogue: 'a' },
    { yard: 'a', gate: 'a' }, { ...devices, gate: 2 }]) {
    writeFileSync(source.devicesFile, JSON.stringify(data))
    await assert.rejects(prepare(), { message: 'credentials_devices' })
  }
  await assert.rejects(prepareAccount(account, vault, { ...source, deviceIds: JSON.stringify(devices) },
    aliases, controller.signal, transport), { code: 'credentials_devices' })
  rmSync(source.devicesFile)
  await assert.rejects(prepare(), { code: 'credentials_devices' })
  assert.deepEqual(calls, [])
})

test('inline camera changes can reuse the session with the login file unmounted', async t => {
  const { account, vault, calls, file, source, transport, controller } = await fixture(t)
  const inline = { deviceIds: JSON.stringify(devices), credentialsFile: file }
  rmSync(source.devicesFile)
  await prepareAccount(account, vault, inline, aliases, controller.signal, transport)
  rmSync(file)
  const swapped = { yard: devices.gate, gate: devices.yard }
  const config = { deviceIds: JSON.stringify(swapped) }
  assert.ok(await prepareAccount(account, vault, config, aliases, controller.signal, transport))
  assert.deepEqual({ ...vault.state.devices }, swapped)
  assert.deepEqual(calls, ['login', 'house', 'house', 'house', 'house'])
})

test('changed mapping checks inventory and leaves the prior binding intact on failure', async t => {
  const { prepare, source, vault, account, calls } = await fixture(t)
  await prepare()
  writeFileSync(source.devicesFile, JSON.stringify({ ...devices, gate: 'missing' }))
  await assert.rejects(prepare(), { code: 'credentials_devices' })
  assert.deepEqual(calls, ['login', 'house', 'house', 'house', 'house'])
  await vault.close()
  const reopened = await openVault(account, false)
  t.after(() => reopened.close())
  assert.deepEqual({ ...reopened.state.devices }, devices)
})

test('interactive pairing satisfies file startup after a challenge', async t => {
  const { prepare, transport, calls, account, vault } = await fixture(t)
  const answers = [credentials.email, credentials.password]
  await pair(account, vault, async () => answers.shift()!, transport)
  vault.state.devices = devices
  await vault.save()
  assert.ok(await prepare())
  assert.deepEqual(calls, ['login', 'house', 'house'])
})

for (const status of ['captcha', '2fa', 'rejected'] as const) {
  test(status + ' fails closed without retrying, saving or disclosing the vendor response', async t => {
    const { prepare, transport, calls, vault, account } = await fixture(t)
    const original = transport.cloud
    transport.cloud = config => {
      const client = original(config)
      client.login = async () => {
        calls.push('login')
        if (status === 'rejected') throw new Error('sensitive vendor response')
        if (status === 'captcha') return { status, image: 'private', retry: false }
        return { status, method: 'email' }
      }
      return client
    }
    await assert.rejects(prepare(), { message: status === 'rejected' ? 'credentials_rejected' : 'credentials_challenge' })
    assert.deepEqual(calls, ['login'])
    await vault.close()
    await assert.rejects(openVault(account, false), { code: 'missing' })
  })
}

test('startup renews an expired token just once, even on repeated rejection', async t => {
  const { prepare, transport, calls, account, vault, controller } = await fixture(t)
  await prepare()
  assert.ok(await prepare())
  const original = transport.cloud
  transport.cloud = config => {
    const client = original(config)
    client.registerPushToken = async () => { throw new SessionExpiredError('rejected') }
    return client
  }
  await assert.rejects(watch(account, vault, controller.signal, () => assert.fail(), transport,
    { cached: true, async renew() { await prepare(true) } }), PairingRequired)
  assert.equal(calls.filter(c => c === 'login').length, 2)
})

for (const outcome of ['recovered', 'unavailable', 'cancelled']) {
  test('token-only inventory retry after file renewal: ' + outcome, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] })
    const { prepare, transport, calls, account, vault, controller } = await fixture(t)
    await prepare()
    const previous = vault.state.session as { cloud: PersistedSession }
    previous.cloud.tokenExpiresAt = 1
    calls.length = 0
    let attempts = 0
    const original = transport.cloud
    transport.cloud = config => {
      const client = original(config)
      const post = client.post.bind(client)
      client.post = async <T>(...args: Parameters<typeof post>) => {
        if (args[1].endsWith('/get_devs_list')) {
          assert.equal(config.password, '')
          if (++attempts === 1 || outcome !== 'recovered') throw new DOMException('timeout', 'TimeoutError')
        }
        return post<T>(...args)
      }
      return client
    }
    let online = false
    const watching = watch(account, vault, controller.signal, event => {
      online = event.kind === 'online'
      controller.abort()
    }, transport, { cached: true, async renew() { await prepare(true) } })
    await setImmediate()
    assert.equal(attempts, 1)
    assert.equal(vault.state.session, previous)
    if (outcome === 'cancelled') controller.abort()
    t.mock.timers.tick(1000)
    if (outcome === 'recovered') await watching
    else if (outcome === 'cancelled') await assert.rejects(watching, { name: 'AbortError' })
    else await assert.rejects(watching, { code: 'credentials_devices' })
    assert.equal(online, outcome === 'recovered')
    assert.equal(attempts, outcome === 'cancelled' ? 1 : 2)
    assert.equal(calls.filter(c => c === 'login').length, 1)
    if (!online) assert.equal(vault.state.session, previous)
  })
}

test('an idle file-backed account renews during healthy push and prepares video with the replacement token', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: 1_800_000_000_000 })
  const { prepare, transport, calls, account, vault, controller } = await fixture(t)
  const cached = await prepare() // Even a fresh login can expire during a long run.
  const { cloud } = vault.state.session as { cloud: PersistedSession }
  cloud.authToken = 'old'
  cloud.tokenExpiresAt = Date.now() / 1000 + 17 * 60

  const pushes: PushClient[] = []
  const push = transport.push
  transport.push = creds => {
    const client = push(creds) as PushClient
    pushes.push(client)
    return client
  }
  const access: SessionAccess[] = []
  const scans: string[] = [], opened: string[] = []
  let inventory: ReturnType<typeof preparePulls>
  const watching = watch(account, vault, controller.signal, (event, current) => {
    if (event.kind !== 'online' || event.serial !== devices.yard) return
    access.push(current)
    inventory = preparePulls(account, vault, current, (account, vault) => {
      const client = stationClient(account, vault)
      const cloud = Reflect.get(client, 'mega')
      Object.assign(cloud, {
        async post(_: string, path: string) {
          if (!path.endsWith('/get_devs_list')) return {}
          scans.push(cloud.auth.authToken)
          return { devices: [{ device_sn: devices.yard, category: 'eufy_security', device_model: 'T8160' }] }
        },
      })
      Object.assign(client, {
        async getDevice() {
          opened.push(cloud.auth.authToken)
          return { camera: () => ({ live: () => Object.assign(new EventEmitter(), { stop() {} }) }) }
        },
      })
      return client
    })
    inventory.start()
  }, transport, { cached, async renew() { await prepare(true) } })

  try {
    await setImmediate()
    pushes[0].setPersistentIds(['already-seen'])
    pushes[0].emit('push', { eventType: 3101, payload: {}, raw: {} })
    await setImmediate()
    // Refresh at 10 min as usual. The token leaves the SDK's five-minute
    // validity window at 12 min, well before the following inventory scan.
    t.mock.timers.tick(10 * 60_000)
    await setImmediate()
    assert.deepEqual(scans, ['old', 'old'])
    t.mock.timers.tick(2 * 60_000)
    await setImmediate()
    assert.deepEqual(scans, ['old', 'old', 'token'])
    assert.deepEqual(opened, [])
    assert.equal(access.length, 2)
    assert.ok(access[0].signal.aborted)
    assert.deepEqual(pushes[1].getPersistentIds(), ['already-seen'])
    const pull = new AbortController()
    const done = inventory!.stream(devices.yard, pull.signal, () => {})
    await setImmediate()
    assert.deepEqual(opened, ['token'])
    pull.abort()
    await setImmediate()
    t.mock.timers.tick(0)
    await done
    assert.equal(calls.filter(c => c === 'login').length, 2)
  } finally {
    controller.abort()
    await watching
  }
})

test('overlapping rejection reports trigger one login, then immediate rejection stops the account', async t => {
  const { prepare, transport, calls, account, vault, controller } = await fixture(t)
  await prepare()
  const reports: SessionAccess[] = []
  const watching = watch(account, vault, controller.signal, (_, access) => reports.push(access), transport,
    { cached: true, async renew() { await prepare(true) } })
  await setImmediate()
  assert.equal(reports.length, 2)
  reports[0].expired(new SessionExpiredError('first camera'))
  reports[1].expired(new SessionExpiredError('second camera'))
  await setImmediate()
  assert.equal(reports.length, 4)
  reports[0].expired(new SessionExpiredError('late report'))
  assert.ok(!reports[2].signal.aborted)
  reports[2].expired(new SessionExpiredError('replacement rejected'))
  await assert.rejects(watching, PairingRequired)
  assert.equal(calls.filter(c => c === 'login').length, 2)
})

test('provider hold-off and missing login files never trigger an automatic login', async t => {
  const { prepare, transport, calls, account, vault, controller } = await fixture(t)
  await prepare()
  for (const refusal of [{ contended: true }, { retryAfterMs: 60_000 }, undefined]) {
    const renewal = refusal && { cached: true, async renew() { await prepare(true) } }
    await assert.rejects(watch(account, vault, controller.signal, (_, access) => {
      access.expired(new SessionExpiredError('denied', refusal))
    }, transport, renewal), PairingRequired)
  }
  assert.equal(calls.filter(c => c === 'login').length, 1)
})
