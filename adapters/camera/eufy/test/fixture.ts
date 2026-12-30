// Only replace network calls. Session restore and push decoding run through
// the same SDK as the real worker without contacting Eufy or Google.
import { EventEmitter } from 'node:events'
import { appendFileSync, existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { MegaHttpClient, PushClient, type EufyMega, type PersistedSession } from '@mega-yfue/eufy-sdk'
import type { Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'
import { runWorker } from '../src/worker.ts'
import { stationClient } from '../src/live.ts'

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
      if (mode === 'viewer' || mode === 'snapshot') return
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
    rtcRouteFor: () => undefined,
    registry: {
      lastRefreshPartial: false,
      async getDevices(readParams: boolean) {
        if (readParams !== false) throw new Error('unexpected parameter read')
        return [
          { sn: yard, deviceClass: 'camera', stationSn: station, channel: 1 },
          { sn: station, deviceClass: 'homebase', p2pDid: 'fixture' },
        ]
      },
      serialForFrame(sn: string, channel: number) {
        if (sn === station && channel === 1) return yard
      },
    },
    getP2pSessions: () => new Map(stop ? [[station, { isConnected: true }]] : []),
    async connectStation(sn: string) {
      if (sn !== station || stop) throw new Error('unexpected station target')
      observer.emit('p2pConnect', station)
      stop = onTrigger(() => viewers(1))
    },
    async disconnect() { stop?.() },
  }) as unknown as EufyMega
}

// Substitute the SDK transport, leaving the worker's inventory, video packet
// normalization, timestamp conversion and consumer shutdown in place.
const createClient: typeof stationClient = (...args) => {
  const client = stationClient(...args)
  Object.assign(Reflect.get(client, 'mega'), {
    async post(_: string, path: string) {
      if (!path.endsWith('/get_devs_list')) return {}
      return { devices: [{ device_sn: yard, device_model: 'T8160', category: 'eufy_security' }] }
    },
  })
  Object.assign(client, {
    async getDevice(serial: string) {
      if (serial !== yard) throw new Error('incorrect device selected')
      return { camera: () => ({ live }) }
    },
  })
  return client
}

function live() {
  const log = join(stateDir, '..', 'calls')
  const data = readFileSync(join(stateDir, '..', 'frame.hevc'))
  appendFileSync(log, 'start\n')
  if (mode === 'viewer') viewers(2)
  let count = 0
  let timer: NodeJS.Timeout | undefined
  const consumer = Object.assign(new EventEmitter(), {
    stop() {
      clearInterval(timer)
      appendFileSync(log, 'stop\n')
      if (mode === 'viewer') viewers(0)
    },
  })
  if (mode === 'snapshot') {
    // Join mid-stream, then wait for the host to stop the pull after the IDR.
    const delta = readFileSync(join(stateDir, '..', 'delta.hevc'))
    setImmediate(() => {
      consumer.emit('video', { codec: 'h265', data: delta, sourceTimestamp: 1_800_000_000_000 })
      consumer.emit('video', { codec: 'h265', data, sourceTimestamp: 1_800_000_000_067 })
    })
    return consumer
  }
  timer = setInterval(() => {
    const sourceTimestamp = 1_800_000_000_000 + count++ * 100
    consumer.emit('video', { codec: 'h265', data, sourceTimestamp })
    if (mode === 'finish' && count === 15) consumer.emit('stop')
    if (mode === 'viewer' && count === 20) {
      appendFileSync(log, 'viewer left\n')
      viewers(1)
    }
  }, 100)
  return consumer
}

await runWorker(transport, createClient, createObserver)
