import { createHash, randomUUID } from 'node:crypto'
import {
  classifyDevice, decodeEvent, FcmRegistrar, LoginStatus, MegaHttpClient, MemorySessionStore,
  PushClient, resolveDevice, SessionExpiredError,
  type FcmCredentials, type MegaClientConfig, type PersistedPush, type PersistedSession, type PushEvent,
} from '@mega-yfue/eufy-sdk'
import type { Account, Vault } from './state.ts'

export type Prompt = (label: string, secret: boolean, image?: string) => Promise<string>
export type Camera = { serial: string; name: string; model: string }
export type Notification = { serial: string; kind: 'online' | 'offline' | 'motion'; id?: string; at?: number }

export class PairingRequired extends Error {
  constructor() { super('Eufy authentication expired. Pair this account again.') }
}

type Session = { cloud: PersistedSession; push?: PersistedPush }
type Cloud = Pick<MegaHttpClient, 'auth' | 'login' | 'solveCaptcha' | 'submitVerifyCode' | 'post' | 'registerPushToken'>
type Push = Pick<PushClient, 'on' | 'off' | 'connect' | 'close' | 'setPersistentIds' | 'getPersistentIds'>

// EufyMega's automatic realtime startup lists devices and contacts P2P roots.
// Keep the transport boundary strictly cloud HTTP + push, even during pairing.
export interface Transport {
  cloud(config: MegaClientConfig): Cloud
  register(): Promise<FcmCredentials>
  push(creds: FcmCredentials): Push
}

const sdk: Transport = {
  cloud: config => new MegaHttpClient(config),
  register: () => new FcmRegistrar().register(),
  push: creds => new PushClient(creds),
}

type Device = {
  device_sn: string; device_model?: string; device_type?: number; category?: string; parent_sn?: string
  device_name?: string; device_alias_name?: string; alias_name?: string; p2p_did?: string
}

// Mirror SDK 0.8's cloud inventory queries only. EufyMega.getDevices() also
// sends a params command to each root even when autoRealtime is disabled.
async function inventory(cloud: Cloud): Promise<Camera[]> {
  const houses = await cloud.post<{ house_infos?: { house_id: string }[] }>('house', '/app/house/get_house_list')
  const cameras = new Map<string, Camera>()
  // Shared devices may only be in the unscoped list.
  const queries = [{}, ...(houses.house_infos ?? []).map(({ house_id }) => ({ house_id }))]
  for (const query of queries) {
    const response = await cloud.post<{ devices?: Device[] }>(
      'house', '/app/house/get_devs_list', query, { 'x-accept-encoding': 'gzip' })
    for (const d of response.devices ?? []) {
      if (!d.device_sn || classifyDevice(d).realtime !== 'p2p') continue
      const model = resolveDevice({
        model: d.device_model, deviceType: d.device_type, category: d.category, parentSn: d.parent_sn,
      })
      if (model.codec !== 'camera') continue
      cameras.set(d.device_sn, {
        serial: d.device_sn, model: d.device_model ?? '',
        name: d.device_name || d.device_alias_name || d.alias_name || 'Camera',
      })
    }
  }
  return [...cameras.values()]
}

// Only the interactive pairing process ever receives login credentials. Stage
// the new session until the caller commits it together with the selected aliases.
export async function pair(account: Account, vault: Vault, prompt: Prompt, transport = sdk): Promise<Camera[]> {
  const email = (await prompt('Eufy email', false)).trim()
  const password = await prompt('Eufy password', true)
  if (!email || !password) throw new Error('Email and password are required.')
  const store = new MemorySessionStore()
  const cloud = transport.cloud({ email, password, store, countryCode: account.country, openudid: vault.state.openudid })
  let result = await cloud.login()
  while (result.status !== LoginStatus.Ok) {
    if (result.status === LoginStatus.Captcha) {
      const answer = await prompt('Eufy CAPTCHA', true, result.image)
      if (!answer) throw new Error('CAPTCHA cancelled.')
      result = await cloud.solveCaptcha(answer)
    } else {
      const code = await prompt('Eufy verification code', true)
      if (!code) throw new Error('Verification cancelled.')
      result = await cloud.submitVerifyCode(code)
    }
  }
  const devices = await inventory(cloud)
  const saved = store.load()
  if (!saved) throw new PairingRequired()
  vault.state.session = { cloud: saved } satisfies Session
  return devices
}

// Restrict decoding to push notifications from paired cameras. A HomeBase
// station identifier on its own is insufficient to attribute an alarm.
const visualDetections = new Set([
  'motion', 'personDetected', 'strangerDetected', 'vehicleDetected', 'dogDetected', 'petDetection',
])

function detection(push: PushEvent, serials: Set<string>): Notification | undefined {
  const { deviceSn: serial, payload, raw, eventType } = push
  if (!serial || !serials.has(serial)) return
  const decoded = decodeEvent({ ...push, source: 'push' }, new Set(['motion', 'person_detection']))
  if (!decoded.some(d => visualDetections.has(d.event))) return

  // The cloud repeats a detection as it adds details. Deduplicate its identity,
  // never all same-kind events in a time window. Do not send vendor IDs to Go.
  const key = payload.unique_id || raw.persistentId || raw.id
  const id = key ? createHash('sha256').update(JSON.stringify([serial, eventType, key])).digest('hex') : randomUUID()
  const timestamp = payload.event_time ?? raw.payload.event_time ?? payload.trigger_time ?? raw.sent
  if (timestamp == null) return { serial, kind: 'motion', id }
  const value = Number(timestamp)
  const at = value < 1e12 ? value * 1000 : value
  if (!Number.isSafeInteger(at) || at <= 0) return
  return { serial, kind: 'motion', id, at }
}

// Connection health reports push coverage, not the physical camera's power
// state. PushClient owns transient socket backoff and reconnects.
async function listen(client: Push, push: PersistedPush, vault: Vault, signal: AbortSignal,
                      emit: (event: Notification) => void): Promise<void> {
  const serials = new Set(Object.values(vault.state.devices))
  const done = Promise.withResolvers<void>()
  const stop = () => done.resolve()
  let connected = false
  function health(active: boolean) {
    if (connected === active || signal.aborted) return
    connected = active
    for (const serial of serials) emit({ serial, kind: active ? 'online' : 'offline' })
  }
  const online = () => health(true)
  const offline = () => health(false)
  const error = (err: Error) => {
    offline()
    // 0.8 reports MCS credential rejection only after three failed attempts.
    if (err.message.startsWith('MCS login error:')) done.reject(new PairingRequired())
  }
  let pending = Promise.resolve()
  function receive(event: PushEvent) {
    if (!connected || signal.aborted) return
    const note = detection(event, serials)
    if (note) emit(note)
    // The SDK accumulates IDs until its next login. Bound the replay history
    // during long-lived connections and preserve it for a process restart.
    const ids = client.getPersistentIds().slice(-512)
    client.setPersistentIds(ids)
    push.persistentIds = [...ids]
    pending = pending.then(() => vault.save()).catch(done.reject)
  }

  client.setPersistentIds([...push.persistentIds])
  client.on('connect', online).on('disconnect', offline).on('push', receive).on('error', error)
  signal.addEventListener('abort', stop, { once: true })
  try {
    if (signal.aborted) return
    client.connect()
    await done.promise
  } finally {
    signal.removeEventListener('abort', stop)
    client.off('connect', online).off('disconnect', offline).off('push', receive)
    // A socket may still produce a final error as close completes.
    client.on('error', () => {}).off('error', error)
    client.close()
    await pending
  }
}

// SDK 0.8's FCM registration API has no cancellation or fetch deadline.
// Bound the wait even while the worker is still able to send heartbeats.
// Late completions can only reach the SDK's in-memory store.
async function startup<T>(task: Promise<T>, signal: AbortSignal): Promise<T> {
  const interrupted = Promise.withResolvers<never>()
  const abort = () => interrupted.reject(signal.reason)
  signal.addEventListener('abort', abort, { once: true })
  if (signal.aborted) abort()
  try {
    return await Promise.race([task, interrupted.promise])
  } finally {
    signal.removeEventListener('abort', abort)
  }
}

export async function watch(account: Account, vault: Vault, signal: AbortSignal,
                            emit: (event: Notification) => void, transport = sdk): Promise<void> {
  if (signal.aborted) return
  const session = vault.state.session as Session | undefined
  if (!session?.cloud) throw new PairingRequired()
  const store = new MemorySessionStore()
  store.save(session.cloud)
  // MegaHttpClient restores a usable session in its constructor. Never call
  // login or supply credentials here, including when the cloud rejects it.
  const cloud = transport.cloud({
    email: '', password: '', store, countryCode: account.country, openudid: vault.state.openudid,
  })
  if (!cloud.auth) throw new PairingRequired()
  const deadline = AbortSignal.any([signal, AbortSignal.timeout(90_000)])
  let push = session.push
  try {
    if (!push) {
      const creds = await startup(transport.register(), deadline)
      if (signal.aborted) return
      // Reuse this registration even if Eufy's cloud is temporarily down.
      push = session.push = { creds, persistentIds: [] }
      await vault.save()
    }
    if (signal.aborted) return
    await startup(cloud.registerPushToken(push.creds.fcmToken), deadline)
  } catch (err) {
    if (signal.aborted) return
    if (err instanceof SessionExpiredError) throw new PairingRequired()
    throw err
  }
  if (signal.aborted) return
  const saved = store.load()
  if (!saved) throw new PairingRequired()
  vault.state.session = { cloud: saved, push } satisfies Session
  await vault.save()
  if (!signal.aborted) await listen(transport.push(push.creds), push, vault, signal, emit)
}
