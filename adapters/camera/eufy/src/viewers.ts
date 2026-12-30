import timers from 'node:timers/promises'
import { SessionExpiredError, type EufyMega, type P2PFrame } from '@mega-yfue/eufy-sdk'
import { cloudInventory, stationClient, usesP2P } from './live.ts'
import { startup } from './sdk.ts'
import type { Stream } from './media.ts'
import type { Account, Vault } from './state.ts'

type Routes = Map<string, Map<number, string>>
const refreshMs = 10 * 60_000
const retryMs = 30_000

async function routes(client: EufyMega, selected: Set<string>, signal: AbortSignal): Promise<Routes> {
  const deadline = AbortSignal.any([signal, AbortSignal.timeout(retryMs)])
  const { devices, registry } = await startup(cloudInventory(client, deadline), deadline)
  if (registry.lastRefreshPartial !== false) throw new Error('Incomplete camera inventory')
  // Listen only on separate hubs. A standalone camera could be kept
  // awake by a persistent connection to its own station.
  const hubs = new Set(devices
    .filter(d => d.deviceClass === 'homebase' && d.p2pDid && usesP2P(client, d.sn))
    .map(d => d.sn))
  const stations: Routes = new Map()
  for (const { sn, deviceClass, stationSn, channel } of devices) {
    if (!selected.has(sn) || deviceClass !== 'camera' || !stationSn || !hubs.has(stationSn) ||
        channel === undefined || !Number.isInteger(channel) || channel < 0 || channel >= 255 ||
        registry.serialForFrame(stationSn, channel) !== sn) continue
    let cameras = stations.get(stationSn)
    if (!cameras) stations.set(stationSn, cameras = new Map())
    cameras.set(channel, sn)
  }
  return stations
}

// SDK 0.8.0 reopens a connected station if its socket is closed directly.
// Its session manager unregisters the station before closing the socket.
function retireStation(client: EufyMega, station: string) {
  const p2p = Reflect.get(client, 'p2p') as { manager: { close(sn: string): Promise<void> } }
  return p2p.manager.close(station)
}

// The station counts live streams per camera. Wi-Fi reports, light
// changes and station-level traffic are not evidence of a viewer.
export function viewerCount(frame: Pick<P2PFrame, 'commandId' | 'dataType' | 'json'>) {
  if (frame.commandId !== 1351 || frame.dataType !== 2 || frame.json?.cmd !== 6246) return
  const value = (frame.json.payload as { num?: unknown } | undefined)?.num
  if (typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 && value <= 255) return value
}

// The control connection never opens video. Only an independently authorized
// Go request can start a media session, which is itself counted by HomeBase.
export class Viewers {
  private readonly selected: Set<string>
  private readonly publish: (serial: string, active: boolean) => void
  private readonly online = new Set<string>()
  private readonly external = new Set<string>()
  private readonly pulling = new Set<string>()
  private readonly released = new Map<string, number>()

  constructor(selected: string[], publish: (serial: string, active: boolean) => void) {
    this.selected = new Set(selected)
    this.publish = publish
  }

  health(serial: string, online: boolean) {
    if (!this.selected.has(serial)) return
    if (online) this.online.add(serial)
    else {
      this.online.delete(serial)
      this.external.delete(serial) // OFFLINE already clears the core's demand.
    }
  }

  private update(serial: string, active: boolean) {
    if (active === this.external.has(serial)) return
    if (active) this.external.add(serial)
    else this.external.delete(serial)
    this.publish(serial, active)
  }

  count(serial: string, n: number) {
    if (!this.online.has(serial)) return
    if (n === 0) this.released.delete(serial)
    // A delayed notification for our own stream can outlive SDK teardown.
    // Ignore a lone viewer briefly until zero confirms our departure.
    const local = this.pulling.has(serial) || performance.now() < (this.released.get(serial) ?? 0)
    this.update(serial, n > (local ? 1 : 0))
  }

  track(stream: Stream): Stream {
    return async (serial, signal, emit, trace) => {
      if (!this.selected.has(serial)) return stream(serial, signal, emit, trace)
      this.pulling.add(serial)
      try { await stream(serial, signal, emit, trace) }
      finally {
        this.pulling.delete(serial)
        this.released.set(serial, performance.now() + 3000)
      }
    }
  }

  // One control session per selected wired station, shared across its cameras.
  // Keep monitoring errors isolated from FCM and already authorized media.
  async watch(account: Account, vault: Vault, signal: AbortSignal, create = stationClient,
              expired?: (error: SessionExpiredError) => void) {
    // Station key lookups can report expiry through an event even when
    // the SDK keeps connecting. The account owner alone handles renewal.
    const onError = (error: unknown) => {
      if (!signal.aborted && error instanceof SessionExpiredError) expired?.(error)
    }
    while (!signal.aborted) {
      const client = create(account, vault)
      client.on('error', onError).on('sessionExpired', onError)
      let stations: Routes = new Map()
      try {
        client.on('p2p', frame => {
          if (signal.aborted) return
          const serial = stations.get(frame.stationSn)?.get(frame.channel)
          const n = viewerCount(frame)
          if (serial && n !== undefined) this.count(serial, n)
        })
        client.on('p2pClose', station => {
          for (const serial of stations.get(station)?.values() ?? []) this.update(serial, false)
        })
        let refreshAt = 0
        while (!signal.aborted) {
          if (Date.now() >= refreshAt) {
            const next = await routes(client, this.selected, signal)
            // Withdraw old demand before reassigning any channel. Only
            // hubs that lost their last selected camera need to close.
            const retired: string[] = []
            for (const [station, cameras] of stations) {
              const current = next.get(station)
              if (!current) retired.push(station)
              for (const [channel, sn] of cameras) {
                if (current?.get(channel) !== sn) this.update(sn, false)
              }
            }
            stations = next
            refreshAt = Date.now() + refreshMs
            await Promise.all(retired.map(sn => retireStation(client, sn)))
          }
          signal.throwIfAborted()
          const sessions = client.getP2pSessions()
          await Promise.allSettled([...stations.keys()].map(async station => {
            if (!sessions.get(station)?.isConnected) {
              const deadline = AbortSignal.any([signal, AbortSignal.timeout(20_000)])
              await startup(client.connectStation(station, deadline), deadline).catch(onError)
            }
          }))
          await timers.setTimeout(stations.size ? retryMs : refreshMs, undefined, { signal })
        }
      } catch (error) { onError(error) }
      finally {
        stations.clear()
        for (const serial of this.external) this.update(serial, false)
        await client.disconnect().catch(() => {})
      }
      await timers.setTimeout(retryMs, undefined, { signal }).catch(() => {})
    }
  }
}
