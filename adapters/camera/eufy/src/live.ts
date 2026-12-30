import {
  EufyMega, MemorySessionStore, type EufyDevice, type LiveStreamConsumer, type LiveVideoFrame, type PersistedSession,
  type Logger,
} from '@mega-yfue/eufy-sdk'
import { setTimeout as delay } from 'node:timers/promises'
import { startup } from './sdk.ts'
import type { Account, Vault } from './state.ts'
import type { Stream } from './media.ts'
import type { Trace } from './trace.ts'

const prefix = Buffer.from([0, 0, 1])
const startCode = Buffer.from([0, 0, 0, 1])

// The SDK exposes unchecked device Unix milliseconds. Use only differences
// between adjacent valid stamps, never an absolute camera clock on the wire.
// A gap longer than a second is outside the supported live cadence. Rebase
// there, across clock resets, and on either side of a missing stamp.
function relativeClock(now: () => number) {
  const maxStepMs = 1000
  let previous: number | undefined
  let lastArrival: number | undefined
  let elapsed = 0
  return (source?: number) => {
    const arrival = now()
    // Reject timestamps in seconds or microseconds as well as invalid u64s.
    const stamp = source !== undefined && Number.isSafeInteger(source) && source >= 1e12 && source < 1e13
      ? source : undefined
    if (lastArrival !== undefined) {
      const step = stamp !== undefined && previous !== undefined ? stamp - previous : 0
      elapsed += step > 0 && step <= maxStepMs ? step : Math.max(1, Math.min(maxStepMs, arrival - lastArrival))
    }
    previous = stamp
    lastArrival = arrival
    return elapsed
  }
}

// A station may send parameter sets only on the first random access point.
// Keep a bounded copy per kind in this pull only. Derive IDR from the NALs,
// since the station's keyframe flag is not authoritative.
export function videoPackets(emit: Parameters<Stream>[2], now = () => performance.now()) {
  let current: string | undefined
  const sets = new Map<number, Buffer[]>()
  const relativeTime = relativeClock(now)
  return ({ data, codec, sourceTimestamp }: Pick<LiveVideoFrame, 'data' | 'codec' | 'sourceTimestamp'>) => {
    if (codec !== 'h264' && codec !== 'h265') throw new Error('Unsupported camera codec')
    if (codec !== current) {
      sets.clear()
      current = codec
    }
    if (data.length > 8 << 20) throw new Error('Oversized camera frame')
    const hevc = codec === 'h265'
    const required = hevc ? [32, 33, 34] : [7, 8]
    const present = new Set<number>()
    let random = false
    let bytes = 0
    let count = 0
    for (let i = data.indexOf(prefix); i >= 0;) {
      const start = i + prefix.length
      i = data.indexOf(prefix, start)
      if (++count > 256 || start >= data.length) throw new Error('Invalid camera frame')
      const type = hevc ? (data[start] >> 1) & 63 : data[start] & 31
      if (hevc ? type >= 16 && type <= 21 : type === 5) random = true
      if (!required.includes(type)) continue
      const end = i < 0 ? data.length : data[i - 1] === 0 ? i - 1 : i
      bytes += end - start
      if (bytes > 65536 || end <= start) throw new Error('Invalid camera parameters')
      if (!present.has(type)) sets.set(type, [])
      present.add(type)
      sets.get(type)!.push(Buffer.from(data.subarray(start, end)))
    }
    if (random && present.size !== required.length && required.every(t => sets.has(t))) {
      const headers = required.flatMap(t => sets.get(t)!.flatMap(nal => [startCode, nal]))
      data = Buffer.concat([...headers, data])
    }
    emit({ codec, data, ptsMs: relativeTime(sourceTimestamp) })
  }
}

// SDK 0.8.0's public cold getDevice() refreshes every root's parameters over
// P2P, including unrelated battery cameras. Prime its registry explicitly
// with the same cloud-only call as its poller. Never proceed on a cache miss.
export async function cloudInventory(client: EufyMega, signal: AbortSignal) {
  signal.throwIfAborted()
  const registry = Reflect.get(client, 'registry') as {
    getDevices(readParams: boolean): Promise<EufyDevice[]>
    lastRefreshPartial: boolean
    serialForFrame(station: string, channel: number): string | undefined
  } | undefined
  if (!client.loggedIn || !registry?.getDevices) throw new Error('Camera session unavailable')
  const devices = await registry.getDevices(false)
  signal.throwIfAborted()
  return { devices, registry }
}

// SDK 0.8.0 can route a camera's live video over RTC even when its
// station uses P2P for control. Check the route for the operation at hand.
export function usesP2P(client: EufyMega, serial: string, purpose?: 'live') {
  const rtcRouteFor: unknown = Reflect.get(client, 'rtcRouteFor')
  return typeof rtcRouteFor === 'function' && rtcRouteFor.call(client, serial, purpose) === undefined
}

// SDK 0.8 can infer wired power from a missing battery capability. Require
// affirmative evidence from this camera, never from its parent station.
// Both supply modes can have SDK defaults even without a device report.
function livePower(client: EufyMega, device: Awaited<ReturnType<EufyMega['getDevice']>>, listed: EufyDevice) {
  const battery = device.thingValue?.('device_is_battery_device')
  const supply = device.thingValue?.('device_power_supply_mode')
  const mains = battery === 'false' || battery === '0' ||
    (listed.params?.[6445] !== undefined && (supply === '2' || supply === '5')) ||
    (supply === undefined && listed.params?.[2111] !== undefined && device.thingValue?.('power_source_mode') === '3')
  return mains && client.powerTierOf(listed.sn) === 'wired' ? 'wired' : 'battery'
}

export async function resolveCamera(client: EufyMega, serial: string, signal: AbortSignal,
                                    { devices, registry }: Awaited<ReturnType<typeof cloudInventory>>, trace?: Trace) {
  signal.throwIfAborted()
  const listed = devices.find(d => d.sn === serial)
  if (!listed) throw new Error('Paired camera unavailable')
  const device = await client.getDevice(serial)
  signal.throwIfAborted()
  const camera = device.camera?.()
  if (!camera?.live) throw new Error('Live video unavailable')

  // Leave unknown routes, standalone cameras and ambiguous channels
  // to the SDK's normal live path.
  const { stationSn, channel } = listed
  if (listed.realtime === 'p2p' && stationSn && stationSn !== serial &&
      devices.some(d => d.sn === stationSn && d.p2pDid) &&
      channel !== undefined && registry.serialForFrame?.(stationSn, channel) === serial &&
      usesP2P(client, serial, 'live')) {
    // connectStation awaits the connect event instead of polling every
    // 200 ms. Keep the SDK's 10 s bound, including the initial key lookup.
    // With sessionPerCamera off, live() uses this pull's existing station.
    const deadline = AbortSignal.any([signal, AbortSignal.timeout(10_000)])
    trace?.('connect-start')
    await startup(client.connectStation(serial, deadline), deadline)
    deadline.throwIfAborted()
    trace?.('station-ready')
  }
  trace?.('live-request')
  return camera.live({ signal, powered: livePower(client, device, listed), lingerMs: 0, preBufferSeconds: 0 })
}

type Pull = {
  open: (serial: string, signal: AbortSignal) => Promise<Pick<LiveStreamConsumer, 'on' | 'stop'>>
  close: () => Promise<void>
}

export function stationClient(account: Account, vault: Vault, logger?: Logger) {
  const session = vault.state.session as { cloud?: PersistedSession } | undefined
  if (!session?.cloud) throw new Error('Camera session unavailable')
  const store = new MemorySessionStore()
  store.save(structuredClone(session.cloud))
  return new EufyMega({
    email: '', password: '', store, countryCode: account.country, openudid: vault.state.openudid, logger,
    autoRealtime: false, pollMs: 0, storedSnapshotCache: false, noBroadcast: true,
    // A pull and the optional control listener each own a separate client.
    sessionPerCamera: false,
  })
}

// SDK 0.8 schedules even a zero-linger stop on a timer. Disconnecting in
// the same turn closes the station before its queued stop can run. The SDK
// then resolves a NEW session for that command and leaves it connected.
// Drain the timer first. A command blocked on a previous reply can still
// reconnect later, so close late arrivals on this retired client only.
export async function releasePull(client: {
  on(event: 'p2pConnect', listener: () => void): unknown
  disconnect(): Promise<void>
}) {
  client.on('p2pConnect', () => { void client.disconnect().catch(() => {}) })
  await delay(0)
  await client.disconnect()
}

// Each wake owns its client. Release the consumer AND close its station
// even when cancellation races startup.
export function liveStream(create: (trace?: Trace) => Pull): Stream {
  return async (serial, signal, emit, trace) => {
    if (signal.aborted) return
    const pull = create(trace)
    const done = Promise.withResolvers<void>()
    let handle: Awaited<ReturnType<Pull['open']>> | undefined
    const stop = () => done.resolve()
    signal.addEventListener('abort', stop, { once: true })
    const packet = videoPackets(emit)
    try {
      void pull.open(serial, signal).then(consumer => {
        if (signal.aborted) {
          consumer.stop()
          return
        }
        handle = consumer
        let delivered = false
        consumer.on('error', done.reject)
        consumer.on('budget', () => trace?.('battery-budget'))
        consumer.on('stop', reason => {
          // A station can end a working stream with no reason or a peer END.
          // Neither proves sleep. Keep failed starts and transport loss retryable.
          if (signal.aborted || delivered && (reason === undefined || reason === 'peer-closed')) stop()
          else done.reject(new Error('Camera stream interrupted'))
        })
        consumer.on('video', frame => {
          if (signal.aborted) return
          try {
            packet(frame)
            delivered = true
          } catch (err) { done.reject(err) }
        })
      }).catch(done.reject)
      await done.promise
    } finally {
      signal.removeEventListener('abort', stop)
      try { handle?.stop() } finally { await pull.close() }
    }
  }
}
