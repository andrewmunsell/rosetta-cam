import { setTimeout as delay } from 'node:timers/promises'
import { SessionExpiredError, type P2PFrame } from '@mega-yfue/eufy-sdk'
import { cloudInventory, stationClient, usesP2P } from './live.ts'
import type { Stream } from './media.ts'
import type { Account, Vault } from './state.ts'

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
      try {
        const { devices, registry } = await cloudInventory(client, signal)
        if (registry.lastRefreshPartial !== false) throw new Error('Incomplete camera inventory')
        // Only a separate hub can hold the control connection without
        // risking a persistent connection to a battery camera.
        const hubs = new Set(devices
          .filter(d => d.deviceClass === 'homebase' && d.p2pDid && usesP2P(client, d.sn))
          .map(d => d.sn))
        const stations = new Map<string, Map<number, string>>()
        for (const { sn, deviceClass, stationSn, channel } of devices) {
          if (!this.selected.has(sn) || deviceClass !== 'camera' || !stationSn || !hubs.has(stationSn) ||
              channel === undefined || !Number.isInteger(channel) || channel < 0 || channel >= 255 ||
              registry.serialForFrame(stationSn, channel) !== sn) continue
          let cameras = stations.get(stationSn)
          if (!cameras) stations.set(stationSn, cameras = new Map())
          cameras.set(channel, sn)
        }
        if (!stations.size) return
        client.on('p2p', frame => {
          if (signal.aborted) return
          const serial = stations.get(frame.stationSn)?.get(frame.channel)
          const n = viewerCount(frame)
          if (serial && n !== undefined) this.count(serial, n)
        })
        client.on('p2pClose', station => {
          for (const serial of stations.get(station)?.values() ?? []) this.update(serial, false)
        })
        // SDK reconnects after a session loss. Also cover a failed first
        // connection or failed reconnect, without polling a battery camera.
        while (!signal.aborted) {
          await Promise.allSettled([...stations.keys()].map(async station => {
            if (!client.getP2pSessions().get(station)?.isConnected) {
              const deadline = AbortSignal.any([signal, AbortSignal.timeout(20_000)])
              await client.connectStation(station, deadline).catch(onError)
            }
          }))
          await delay(30_000, undefined, { signal })
        }
      } catch (error) { onError(error) }
      finally {
        await client.disconnect().catch(() => {})
        for (const serial of this.external) this.update(serial, false)
      }
      await delay(30_000, undefined, { signal }).catch(() => {})
    }
  }
}
