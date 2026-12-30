// Only replace network calls. Session restore and push decoding run through
// the same SDK as the real worker without contacting Eufy or Google.
import { EventEmitter } from 'node:events'
import { appendFileSync, existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { MegaHttpClient, PushClient, type EufyMega, type PersistedSession } from '@mega-yfue/eufy-sdk'
import type { Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'
import { runWorker } from '../src/worker.ts'
import type { Stream } from '../src/media.ts'

const [, , stateDir, encryptionKeyFile, mode] = process.argv
const yard = 'T8160fixture'
const station = 'T8030fixture'
const cloud: PersistedSession = {
  userId: 'fixture', accountUserId: 'fixture', authToken: 'token', region: 'us-pr', countryCode: 'US',
  openudid: '0011223344556677', shareKey: '00'.repeat(16), keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
}
if (mode !== 'bootstrap') {
  const vault = await openVault({ name: 'home', country: 'US', stateDir, encryptionKeyFile }, true)
  vault.state.session = { cloud: { ...cloud, openudid: vault.state.openudid } }
  vault.state.devices.yard = yard
  await vault.save()
  await vault.close()
}

function onTrigger(callback: () => void) {
  const timer = setInterval(() => {
    if (!existsSync(join(stateDir, '..', 'trigger'))) return
    clearInterval(timer)
    callback()
  }, 10)
  return () => clearInterval(timer)
}

const transport: Transport = {
  cloud(config) {
    const client = new MegaHttpClient(config)
    client.login = async () => {
      if (mode !== 'bootstrap' || config.email !== 'fixture@example.org' || config.password !== 'test-only') {
        throw new Error('unexpected login')
      }
      config.store!.save({ ...cloud, openudid: config.openudid! })
      return { status: 'ok', session: { ...cloud, raw: {} } }
    }
    client.post = async <T>(_service: string, path: string) => {
      if (config.password || config.email) throw new Error('unexpected credentials')
      if (path === '/app/house/get_devs_list') return { devices: [
        { device_sn: yard, device_model: 'T8160', category: 'eufy_security', parent_sn: station },
      ] } as T
      return {} as T
    }
    return client
  },
  async register() {
    return { fid: 'fixture', androidId: '1', securityToken: 'token', fcmToken: 'fcm', createdAt: 1 }
  },
  push(creds) {
    const client = new PushClient(creds)
    client.connect = () => {
      client.emit('connect')
      if (mode === 'viewer') return
      client.close = onTrigger(() => {
        client.emit('push', {
          stationSn: station, deviceSn: yard, eventType: 3101,
          payload: { unique_id: 'motion-id' }, raw: { payload: { event_time: String(Date.now()) } },
        })
      })
    }
    return client
  },
}

// Reproduce a HomeBase 3 viewer-count sequence without sending a motion push.
// The station counts our own pull as well as the original app viewer.
const observer = new EventEmitter()
function viewers(num: number) {
  observer.emit('p2p', {
    commandId: 1351, dataType: 2, stationSn: station, channel: 1,
    json: { cmd: 6246, payload: { num } },
  })
}

function createObserver(): EufyMega {
  if (mode !== 'viewer') throw new Error('unexpected station connection')
  let stop: (() => void) | undefined
  return Object.assign(observer, {
    loggedIn: true,
    registry: {
      async getDevices(readParams: boolean) {
        if (readParams !== false) throw new Error('unexpected parameter read')
        return [{ sn: yard, stationSn: station, channel: 1 }]
      },
      serialForFrame(sn: string, channel: number) {
        if (sn === station && channel === 1) return yard
      },
    },
    getP2pSessions: () => new Map(stop ? [[station, { isConnected: true }]] : []),
    async connectStation(sn: string) {
      if (sn !== yard || stop) throw new Error('unexpected station target')
      observer.emit('p2pConnect', station)
      stop = onTrigger(() => viewers(1))
    },
    async disconnect() { stop?.() },
  }) as unknown as EufyMega
}

// Use the same serial as the synthetic push. Keep sending a real HEVC IDR
// until the proxy releases the stream or the camera ends it first.
const stream: Stream = async (serial, signal, emit) => {
  if (serial !== yard) throw new Error('incorrect device selected')
  const log = join(stateDir, '..', 'calls')
  const data = readFileSync(join(stateDir, '..', 'frame.hevc'))
  appendFileSync(log, 'start\n')
  if (mode === 'viewer') viewers(2)
  await new Promise<void>(resolve => {
    let ptsMs = 0
    const stop = () => {
      clearInterval(timer)
      signal.removeEventListener('abort', stop)
      appendFileSync(log, 'stop\n')
      if (mode === 'viewer') viewers(0)
      resolve()
    }
    const timer = setInterval(() => {
      emit({ codec: 'h265', data, ptsMs })
      ptsMs += 100
      if (mode === 'finish' && ptsMs >= 1500) stop()
      if (mode === 'viewer' && ptsMs === 2000) {
        appendFileSync(log, 'viewer left\n')
        viewers(1)
      }
    }, 100)
    signal.addEventListener('abort', stop, { once: true })
  })
}

await runWorker(transport, stream, createObserver)
