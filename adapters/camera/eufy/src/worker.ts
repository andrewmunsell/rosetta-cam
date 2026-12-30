import { Socket } from 'node:net'
import { fileURLToPath } from 'node:url'
import protobuf from 'protobufjs'
import { stationClient } from './live.ts'
import { preparePulls } from './inventory.ts'
import { startTrace } from './trace.ts'
import { Viewers } from './viewers.ts'
import { serveMedia, type Stream } from './media.ts'
import { openVault, VaultError, type Vault } from './state.ts'
import { CredentialsError } from '../../shared/credentials.mts'
import { PairingRequired, prepareAccount, watch, type Transport } from './sdk.ts'

// Read the exact schema used by the Go host. No dynamic imports, ports or
// files chosen by the configuration are used to locate executable code.
const schema = protobuf.loadSync(fileURLToPath(
  new URL('../../../../internal/worker/wire/worker.proto', import.meta.url)))
const Init = schema.lookupType('rosetta.worker.v1.Init')
const Event = schema.lookupType('rosetta.worker.v1.Event')
const Kind = schema.lookupEnum('rosetta.worker.v1.Kind').values
const version = 1
const limit = 64 * 1024

type InitMessage = { version: number; account: string; devices: string[]; settings: Record<string, string> }

async function initialize(socket: Socket) {
  let buffer = Buffer.alloc(0)
  for await (const chunk of socket.iterator({ destroyOnReturn: false })) {
    if (buffer.length + chunk.length > limit + 4) break
    buffer = Buffer.concat([buffer, chunk])
    if (buffer.length < 4) continue
    const length = buffer.readUInt32BE()
    if (length === 0 || length > limit || buffer.length > length + 4) break
    if (buffer.length < length + 4) continue
    const init = Init.toObject(Init.decode(buffer.subarray(4))) as InitMessage
    if (init.version !== version || !init.account || !init.devices?.length) break
    const { country, stateDir, encryptionKeyFile } = init.settings
    if (!country || !stateDir || !encryptionKeyFile) break
    const follow: unknown = JSON.parse(init.settings.followDevices ?? '[]')
    if (!Array.isArray(follow) || follow.some(id => !init.devices.includes(id))) throw new PairingRequired()
    return { follow, source: init.settings, account: { name: init.account, country, stateDir, encryptionKeyFile }, devices: init.devices }
  }
  throw new PairingRequired()
}

export async function runWorker(transport?: Transport, createClient = stationClient, createObserver = stationClient) {
  const socket = new Socket({ fd: 3, readable: true, writable: true })
  const controller = new AbortController()
  const cancel = () => controller.abort()
  socket.on('error', cancel).once('end', cancel).once('close', cancel)
  process.once('SIGTERM', cancel)
  let vault: Vault | undefined
  let media: Promise<void> | undefined
  let observer: Promise<void> | undefined
  const send = (kind: string, device?: string, id?: string, atMs?: number) => {
    if (controller.signal.aborted) return
    const data = Event.encode({ version, device, kind: Kind[kind], id, atMs }).finish()
    if (data.length > limit || socket.writableLength + data.length > limit) {
      // Resubscribe with backoff instead of accumulating an unbounded backlog.
      socket.destroy()
      cancel()
      return
    }
    const frame = Buffer.allocUnsafe(4 + data.length)
    frame.writeUInt32BE(data.length)
    frame.set(data, 4)
    socket.write(frame)
  }
  const heartbeat = setInterval(() => send('HEARTBEAT'), 10_000)
  try {
    const { account, devices, follow, source } = await initialize(socket)
    socket.on('data', () => socket.destroy()).resume() // only EOF is expected now
    const hasLogin = source.credentialsFile !== undefined
    const session = vault = await openVault(account, hasLogin)
    const configured = hasLogin || source.devicesFile !== undefined || source.deviceIds !== undefined
    const cached = configured && await prepareAccount(account, session, source, devices, controller.signal, transport)
    const renewal = hasLogin ? {
      cached,
      async renew() {
        await observer
        await prepareAccount(account, session, source, devices, controller.signal, transport, true)
      },
    } : undefined
    const bySerial = new Map<string, string>()
    const byAlias = new Map<string, string>()
    for (const alias of devices) {
      const serial = vault.state.devices[alias]
      if (!serial || bySerial.has(serial)) throw new PairingRequired()
      bySerial.set(serial, alias)
      byAlias.set(alias, serial)
    }
    const viewers = follow.length ? new Viewers(follow.map(alias => session.state.devices[alias]),
      (serial, active) => send(active ? 'VIEW_START' : 'VIEW_END', bySerial.get(serial))) : undefined
    const link = new Socket({ fd: 4, readable: true, writable: true })
    // Keep the host link open across renewals. A wake during a renewal
    // fails immediately, leaving any retry to the host's existing hold.
    let inventory: ReturnType<typeof preparePulls> | undefined
    const pull: Stream = async (...args) => {
      if (!inventory) throw new Error('Camera session unavailable')
      return inventory.stream(...args)
    }
    const trace = source.tracePerformance === '1' ? startTrace : undefined
    media = serveMedia(link, byAlias, controller.signal, viewers?.track(pull) ?? pull, trace).then(cancel, cancel)
    await watch(account, vault, controller.signal, (event, access) => {
      const alias = bySerial.get(event.serial)
      if (!alias || access.signal.aborted) return
      send(event.kind.toUpperCase(), alias, event.id, event.at)
      if (event.kind !== 'motion') viewers?.health(event.serial, event.kind === 'online')
      if (event.kind !== 'online' || inventory) return
      inventory = preparePulls(account, session, access, createClient)
      access.signal.addEventListener('abort', () => {
        inventory = undefined
        for (const [serial, alias] of bySerial) {
          viewers?.health(serial, false)
          send('OFFLINE', alias)
        }
      }, { once: true })
      inventory.start()
      observer = viewers?.watch(account, session, access.signal, createObserver, access.expired).catch(() => {})
    }, transport, renewal)
  } catch (error) {
    const reason = error instanceof CredentialsError ? error.code : undefined
    const denied = reason || error instanceof PairingRequired ||
      (error instanceof VaultError && error.code !== 'locked' && error.code !== 'storage')
    send(denied ? 'DENIED' : 'RETRY', undefined, reason)
  } finally {
    cancel()
    clearInterval(heartbeat)
    process.off('SIGTERM', cancel)
    socket.end()
    await Promise.all([media, observer])
    await vault?.close()
  }
}
