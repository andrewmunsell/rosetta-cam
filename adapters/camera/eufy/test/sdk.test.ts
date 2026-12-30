import assert from 'node:assert/strict'
import { once } from 'node:events'
import { test } from 'node:test'
import {
  MegaHttpClient, PushClient, SessionExpiredError,
  type FcmCredentials, type PersistedSession, type PushEvent,
} from '@mega-yfue/eufy-sdk'
import { pair, PairingRequired, watch, type Notification, type Transport } from '../src/sdk.ts'
import type { Account, Vault } from '../src/state.ts'

const account: Account = { name: 'home', country: 'GB', stateDir: '', encryptionKeyFile: '' }
const session: PersistedSession = {
  userId: 'fixture', accountUserId: 'fixture', authToken: 'token', region: 'eu-pr', countryCode: 'GB',
  openudid: '0011223344556677', shareKey: '00'.repeat(16), keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
}
const creds: FcmCredentials = {
  fid: 'fixture', androidId: '1', securityToken: 'token', fcmToken: 'fcm', createdAt: 1,
}

// Exercise the actual SDK's session hydration, cloud push registration,
// camera classification, and event decoder with network I/O replaced.
function fixture() {
  const vault: Vault = {
    state: { openudid: session.openudid, devices: { yard: 'child' }, session: { cloud: session } },
    async save() {}, async close() {},
  }
  const client = new PushClient(creds)
  client.connect = () => { client.emit('connect') }
  client.close = () => { client.emit('closed') }
  const calls: string[] = []
  const transport: Transport = {
    cloud(config) {
      const cloud = new MegaHttpClient(config)
      cloud.login = async () => {
        calls.push('login')
        assert.equal(config.email, 'fake@example.org')
        assert.equal(config.password, 'test-only password')
        assert.equal(config.countryCode, account.country)
        assert.equal(config.openudid, session.openudid)
        return { status: 'captcha', image: 'data:image/png;base64,AA==', retry: false }
      }
      cloud.solveCaptcha = async answer => {
        assert.equal(answer, 'abcd')
        return { status: '2fa', method: 'email' }
      }
      cloud.submitVerifyCode = async code => {
        assert.equal(code, '123456')
        config.store!.save(session)
        return { status: 'ok', session: { ...session, raw: {} } }
      }
      cloud.post = async <T>(service: string, path: string, body?: unknown) => {
        calls.push(path)
        if (service === 'push') {
          assert.equal(config.email, '')
          assert.equal(config.password, '')
          assert.equal((body as { token: string }).token, creds.fcmToken)
          return {} as T
        }
        assert.equal(service, 'house')
        if (path === '/app/house/get_house_list') return { house_infos: [{ house_id: 'one' }] } as T
        assert.equal(path, '/app/house/get_devs_list')
        const cam = { device_sn: 'child', category: 'eufy_security', device_model: 'T8162', parent_sn: 'base' }
        const base = { device_sn: 'base', category: 'eufy_security', device_model: 'T8030' }
        const extra = 'house_id' in (body as object) ? [{ ...cam, device_name: 'Yard' }] : [base, cam]
        return { devices: extra } as T
      }
      return cloud
    },
    async register() { calls.push('register'); return creds },
    push(saved) { assert.deepEqual(saved, creds); return client },
  }
  return { vault, client, transport, calls }
}

test('interactive pairing handles challenges, deduplicates cameras and excludes the HomeBase', async () => {
  const { vault, transport, calls } = fixture()
  const answers = ['fake@example.org', 'test-only password', 'abcd', '123456']
  const cameras = await pair(account, vault, async (_label, secret, image) => {
    assert.equal(secret, answers.length !== 4)
    assert.equal(image, answers.length === 2 ? 'data:image/png;base64,AA==' : undefined)
    return answers.shift()!
  }, transport)
  assert.deepEqual(cameras, [{ name: 'Yard', serial: 'child', model: 'T8162' }])
  assert.deepEqual(vault.state.session, { cloud: session })
  assert.deepEqual(calls, ['login', '/app/house/get_house_list', '/app/house/get_devs_list', '/app/house/get_devs_list'])
})

test('cancelled challenge leaves an existing account untouched', async () => {
  const { vault, transport, calls } = fixture()
  const prior = vault.state.session
  const answers = ['fake@example.org', 'test-only password', '']
  await assert.rejects(pair(account, vault, async () => answers.shift()!, transport), /cancelled/)
  assert.equal(vault.state.session, prior)
  assert.deepEqual(calls, ['login'])
})

test('restored push-only operation reports coverage and visual detections without login or inventory', async () => {
  const { vault, transport, calls, client } = fixture()
  const notes: Notification[] = []
  const ctrl = new AbortController()
  const ready = once(client, 'connect')
  const listening = watch(account, vault, ctrl.signal, note => notes.push(note), transport)
  await ready
  assert.deepEqual(notes, [{ serial: 'child', kind: 'online' }])
  const event: PushEvent = {
    stationSn: 'base', deviceSn: 'child', eventType: 3101, payload: { unique_id: 'motion-id' },
    raw: { payload: { event_time: '1700000000' } },
  }
  client.emit('push', { ...event, deviceSn: undefined })
  client.emit('push', { ...event, deviceSn: 'unmapped' })
  client.emit('push', { ...event, deviceSn: 'base' })
  client.emit('push', { ...event, eventType: 3103 }) // Doorbell, not motion
  client.emit('push', { ...event, eventType: 3105 }) // Sound
  assert.equal(notes.length, 1)
  client.setPersistentIds(['seen'])
  client.emit('push', event)
  client.emit('push', event)
  client.emit('push', { ...event, payload: { unique_id: 'another' } })
  client.emit('push', { ...event, eventType: 3112 }) // Stranger
  client.emit('disconnect')
  client.emit('push', event)
  client.emit('connect')
  assert.deepEqual(notes.map(e => e.kind), ['online', 'motion', 'motion', 'motion', 'motion', 'offline', 'online'])
  assert.equal(notes[1].at, 1700000000000)
  assert.equal(notes[1].id, notes[2].id)
  assert.notEqual(notes[1].id, notes[3].id)
  assert.doesNotMatch(notes[1].id!, /motion-id/)
  const closed = once(client, 'closed')
  ctrl.abort()
  await listening
  await closed
  client.emit('push', event)
  assert.equal(notes.length, 7)
  assert.deepEqual(vault.state.session, { cloud: session, push: { creds, persistentIds: ['seen'] } })

  const restart = new AbortController()
  const again = watch(account, vault, restart.signal, () => restart.abort(), transport)
  await again
  assert.deepEqual(client.getPersistentIds(), ['seen'])
  assert.deepEqual(calls, ['register', '/app/push/register_push_token', '/app/push/register_push_token'])
})

test('missing, expired and rejected sessions require explicit pairing, never a login loop', async () => {
  const { vault, transport, calls } = fixture()
  const run = () => watch(account, vault, new AbortController().signal, () => assert.fail(), transport)
  vault.state.session = undefined
  await assert.rejects(run(), PairingRequired)
  vault.state.session = { cloud: { ...session, tokenExpiresAt: 1 } }
  await assert.rejects(run(), PairingRequired)
  assert.deepEqual(calls, [])

  vault.state.session = { cloud: session }
  const realCloud = transport.cloud
  transport.cloud = config => ({
    ...realCloud(config), auth: { userId: session.userId, authToken: session.authToken },
    async registerPushToken() { throw new SessionExpiredError('sensitive fixture') },
  })
  await assert.rejects(run(), PairingRequired)
  assert.deepEqual(calls, ['register'])
})

test('cancellation during FCM registration does not write late credentials or start a client', async () => {
  const { vault, transport, calls } = fixture()
  const pending = Promise.withResolvers<FcmCredentials>()
  transport.register = () => pending.promise
  vault.save = async () => assert.fail('unexpected write')
  const ctrl = new AbortController()
  const listening = watch(account, vault, ctrl.signal, () => assert.fail(), transport)
  ctrl.abort()
  await listening
  pending.resolve(creds)
  await Promise.resolve()
  assert.deepEqual(vault.state.session, { cloud: session })
  assert.deepEqual(calls, [])
})

test('socket coverage recovers, persistent push login rejection stops the worker', async () => {
  const { vault, transport, client } = fixture()
  const ready = once(client, 'connect')
  const notes: Notification[] = []
  const listening = watch(account, vault, new AbortController().signal, note => notes.push(note), transport)
  await ready
  client.emit('error', new Error('connection reset'))
  client.emit('disconnect')
  client.emit('connect')
  client.emit('error', new Error('MCS login error: private details'))
  await assert.rejects(listening, PairingRequired)
  assert.deepEqual(notes.map(note => note.kind), ['online', 'offline', 'online', 'offline'])
})
