import assert from 'node:assert/strict'
import { randomBytes } from 'node:crypto'
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test, { type TestContext } from 'node:test'
import { MegaHttpClient, PushClient, SessionExpiredError } from '@mega-yfue/eufy-sdk'
import { readCredentials } from '../../shared/credentials.mts'
import { pair, PairingRequired, prepareAccount, watch, type Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'

const credentials = { email: 'user@example.org', password: '  preserve whitespace  ' }
const devices = { yard: 'camera-one', gate: 'camera-two' }
const aliases = Object.keys(devices)
const doc = { credentials, devices }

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
  write(doc)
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
  const prepare = (renew = false) => prepareAccount(account, vault, file, aliases, controller.signal, transport, renew)
  return { account, file, vault, calls, transport, prepare, write, controller }
}

test('projected file bootstraps by exact ID, reopens encrypted state and reuses session without login', async t => {
  const { account, file, vault, calls, transport, prepare, controller, write } = await fixture(t)
  assert.equal(await prepare(), false)
  assert.deepEqual(calls, ['login', 'house', 'house'])
  assert.deepEqual({ ...vault.state.devices }, devices)
  await vault.close()
  const db = readFileSync(join(account.stateDir, 'state.sqlite'))
  for (const secret of [...Object.values(credentials), ...Object.values(devices)]) assert.ok(!db.includes(secret))
  const reopened = await openVault(account, false)
  t.after(() => reopened.close())
  assert.ok(!JSON.stringify(reopened.state).includes(credentials.password))
  write({ credentials: { ...credentials, password: 'rotated' }, devices })
  assert.ok(await prepareAccount(account, reopened, file, aliases, controller.signal, transport))
  await watch(account, reopened, controller.signal, () => controller.abort(), transport)
  assert.deepEqual(calls, ['login', 'house', 'house', 'push'])
})

test('shared file contract supports vendor-specific credential fields', async t => {
  const { account, file, write } = await fixture(t)
  write({ credentials: { apiKey: 'example' }, devices })
  const request = readCredentials(file, account.stateDir, aliases, fields => ({
    identity: 'example', credentials: { apiKey: fields.apiKey },
  }))
  assert.deepEqual(request.credentials, { apiKey: 'example' })
})

test('bad files, alias mismatches and unsafe paths fail before login without exposing input', async t => {
  const { vault, calls, prepare, write, file, account, transport, controller } = await fixture(t)
  for (const data of ['broken private JSON', 'x'.repeat(65537), null, [], { ...doc, extra: true },
    { credentials: { email: 'name' }, devices }, { credentials: { ...credentials, token: 'private' }, devices },
    { credentials, devices: { yard: 'a' } }, { credentials, devices: { ...devices, rogue: 'a' } },
    { credentials, devices: { yard: 'a', gate: 'a' } }, { credentials, devices: { ...devices, gate: 2 } }]) {
    write(data)
    await assert.rejects(prepare(), /^Error: credentials_(invalid|devices)$/)
  }
  rmSync(file)
  await assert.rejects(prepare(), { code: 'credentials_invalid' })
  const inside = join(account.stateDir, 'login')
  writeFileSync(inside, JSON.stringify(doc))
  symlinkSync(inside, file)
  await assert.rejects(prepare(), { code: 'credentials_invalid' })
  await assert.rejects(prepareAccount(account, vault, tmpdir(), aliases, controller.signal, transport), { code: 'credentials_invalid' })
  assert.deepEqual(calls, [])
})

test('changed mapping checks inventory and leaves the prior binding intact on failure', async t => {
  const { prepare, write, vault, account, calls } = await fixture(t)
  await prepare()
  write({ credentials, devices: { ...devices, gate: 'missing' } })
  await assert.rejects(prepare(), { code: 'credentials_devices' })
  assert.deepEqual(calls.filter(c => c === 'login'), ['login', 'login'])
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
    async () => { await prepare(true) }), PairingRequired)
  assert.equal(calls.filter(c => c === 'login').length, 2)
})
