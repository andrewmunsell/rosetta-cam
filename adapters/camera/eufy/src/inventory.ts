import { isSessionValid, SessionExpiredError, type PersistedSession } from '@mega-yfue/eufy-sdk'
import { cloudInventory, liveStream, releasePull, resolveCamera, stationClient } from './live.ts'
import { startup, type SessionAccess } from './sdk.ts'
import { LiveLog, type Trace } from './trace.ts'
import type { Account, Vault } from './state.ts'

// One unused cloud-only client per account, refreshed at the SDK's normal
// inventory cadence. Never refresh a used registry: 0.8 retains removed
// devices on partial failure. No station connects until the host grants WAKE.
const maxAge = 10 * 60_000
const retry = 60_000

export function preparePulls(account: Account, vault: Vault, { signal, expired }: SessionAccess, create = stationClient) {
  let ready: ReturnType<typeof prepare> | undefined
  let timer: NodeJS.Timeout | undefined

  function discard() {
    clearTimeout(timer)
    timer = undefined
    if (ready) {
      ready.cancel.abort()
      void ready.client.disconnect().catch(() => {})
      ready = undefined
    }
  }
  signal.addEventListener('abort', discard, { once: true })

  function schedule(ms: number) {
    clearTimeout(timer)
    // A warm slot must not outlive the SDK's five-minute token skew.
    // Recheck with isSessionValid when the timer fires, even while idle.
    const cloud = (vault.state.session as { cloud?: PersistedSession })?.cloud
    if (cloud?.tokenExpiresAt && cloud.tokenExpiresAt > 0) {
      // SDK compares whole seconds. Round up a fractional expiry so an
      // early callback cannot repeatedly schedule the same past instant.
      const until = (Math.ceil(cloud.tokenExpiresAt) - 300) * 1000 - Date.now()
      ms = Math.min(ms, Math.max(0, until))
    }
    if (!signal.aborted) timer = setTimeout(() => {
      discard()
      start()
    }, ms).unref()
  }

  function prepare() {
    signal.throwIfAborted()
    const { session, devices } = vault.state
    const cloud = (session as { cloud?: PersistedSession })?.cloud ?? null
    if (!isSessionValid(cloud)) {
      expired()
      throw new Error('Camera session unavailable')
    }
    const log = new LiveLog()
    const client = create(account, vault, log.logger)
    let warm = false
    const started = Date.now()
    const cancel = new AbortController()
    const valid = () => !signal.aborted && vault.state.session === session &&
      vault.state.devices === devices && client.loggedIn && isSessionValid(cloud) &&
      Date.now() >= started && Date.now() - started < maxAge

    // A key lookup can report rejection through an event even if the SDK
    // continues connecting. Revoke the pending grant and any replacement.
    function denied(error: SessionExpiredError) {
      if (!signal.aborted && vault.state.session === session) expired(error)
    }
    client.once('sessionExpired', denied)
    const deadline = AbortSignal.any([signal, cancel.signal, AbortSignal.timeout(30_000)])
    const inventory = startup(cloudInventory(client, deadline), deadline).then(result => {
      if (!valid() || result.registry.lastRefreshPartial !== false) throw new Error('Incomplete camera inventory')
      warm = true
      return result
    }, error => {
      if (error instanceof SessionExpiredError) denied(error)
      throw error
    })
    return { client, cancel, denied, valid, inventory, log, get warm() { return warm } }
  }

  function start() {
    if (signal.aborted || ready || timer) return
    try {
      const slot = ready = prepare()
      schedule(maxAge)
      void slot.inventory.catch(() => {
        if (slot !== ready) return // the pull now owns cleanup
        discard()
        schedule(retry)
      })
    } catch { schedule(retry) }
  }

  function take(trace?: Trace) {
    if (ready && !ready.valid()) discard()
    // Taking the in-flight preparation avoids a duplicate cloud scan on
    // startup. Concurrent wakes each need their own client and stop path.
    const slot = ready ?? prepare()
    slot.log.mark = trace
    trace?.(slot.warm ? 'warm' : 'cold')
    clearTimeout(timer)
    timer = undefined
    ready = undefined
    // Don't double the HTTP work on a cold start or during a cloud outage.
    const refill = (ms: number) => { if (!timer && !ready) schedule(ms) }
    void slot.inventory.then(() => refill(0), () => refill(slot.cancel.signal.aborted ? 0 : retry))
    return {
      async open(serial: string, pull: AbortSignal) {
        const active = AbortSignal.any([pull, signal, slot.cancel.signal])
        const inventory = await startup(slot.inventory, active)
        if (!slot.valid() || !Object.values(vault.state.devices).includes(serial)) {
          throw new Error('Camera authorization changed')
        }
        trace?.('inventory-ready')
        try {
          return await resolveCamera(slot.client, serial, active, inventory, trace)
        } catch (error) {
          if (error instanceof SessionExpiredError) slot.denied(error)
          throw error
        }
      },
      async close() {
        slot.log.mark = undefined
        slot.cancel.abort()
        await releasePull(slot.client)
      },
    }
  }

  return { start, stream: liveStream(take) }
}
