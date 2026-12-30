import { isSessionValid, SessionExpiredError, type PersistedSession } from '@mega-yfue/eufy-sdk'
import { cloudInventory, liveStream, releasePull, resolveCamera, stationClient } from './live.ts'
import { startup } from './sdk.ts'
import { LiveLog, type Trace } from './trace.ts'
import type { Account, Vault } from './state.ts'

// One unused cloud-only client per account, refreshed at the SDK's normal
// inventory cadence. Never refresh a used registry: 0.8 retains removed
// devices on partial failure. No station connects until the host grants WAKE.
const maxAge = 10 * 60_000
const retry = 60_000

export function preparePulls(account: Account, vault: Vault, signal: AbortSignal, create = stationClient) {
  let ready: ReturnType<typeof prepare> | undefined
  let timer: NodeJS.Timeout | undefined
  let generation = new AbortController()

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
    if (!signal.aborted) timer = setTimeout(() => {
      discard()
      start()
    }, ms).unref()
  }

  function prepare() {
    signal.throwIfAborted()
    const { session, devices } = vault.state
    const cloud = (session as { cloud?: PersistedSession })?.cloud ?? null
    if (!isSessionValid(cloud)) throw new Error('Camera session unavailable')
    const log = new LiveLog()
    const client = create(account, vault, log.logger)
    let warm = false
    const started = Date.now()
    const cancel = new AbortController()
    const authorized = generation.signal
    const valid = () => !authorized.aborted && vault.state.session === session &&
      vault.state.devices === devices && client.loggedIn && isSessionValid(cloud) &&
      Date.now() >= started && Date.now() - started < maxAge

    // A key lookup can report rejection through an event even if the SDK
    // continues connecting. Revoke the pending grant and any replacement.
    function denied() {
      if (authorized.aborted || vault.state.session !== session) return
      generation.abort()
      generation = new AbortController()
      discard()
      schedule(retry)
    }
    client.once('sessionExpired', denied)
    const deadline = AbortSignal.any([signal, authorized, cancel.signal, AbortSignal.timeout(30_000)])
    const inventory = startup(cloudInventory(client, deadline), deadline).then(result => {
      if (!valid() || result.registry.lastRefreshPartial !== false) throw new Error('Incomplete camera inventory')
      warm = true
      return result
    }, error => {
      if (error instanceof SessionExpiredError) denied()
      throw error
    })
    return { client, cancel, authorized, valid, inventory, log, get warm() { return warm } }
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
        const active = AbortSignal.any([pull, signal, slot.authorized, slot.cancel.signal])
        const inventory = await startup(slot.inventory, active)
        if (!slot.valid() || !Object.values(vault.state.devices).includes(serial)) {
          throw new Error('Camera authorization changed')
        }
        trace?.('inventory-ready')
        return resolveCamera(slot.client, serial, active, inventory, trace)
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
