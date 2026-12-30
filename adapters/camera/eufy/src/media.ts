import type { Socket } from 'node:net'
import { fileURLToPath } from 'node:url'
import protobuf from 'protobufjs'
import type { Trace } from './trace.ts'

const schema = protobuf.loadSync(fileURLToPath(
  new URL('../../../../internal/worker/wire/worker.proto', import.meta.url)))
const Media = schema.lookupType('rosetta.worker.v1.Media')
const Op = Media.lookupEnum('Op').values
const maxHeader = 64 << 10
const maxPicture = 8 << 20
const maxBuffered = 16 << 20

type Frame = { codec: 'h264' | 'h265'; data: Buffer; ptsMs?: number }
// Resolve when the source finishes normally. Reject on faults so the host
// can retry while the original request is still active.
export type Stream = (serial: string, signal: AbortSignal, emit: (frame: Frame) => void, trace?: Trace) => Promise<void>

// Keep all 64 bits of the host's session ID, including in STOP comparisons.
type Request = { device: string; session: string; op: number; version: number; size: number; trace?: Trace }
type Pull = { session: string; controller: AbortController; done: Promise<void>; next?: Request }

function write(socket: Socket, request: Request, frame?: Frame, completed?: boolean): boolean {
  if (socket.destroyed || !socket.writable) return false
  if (frame && (frame.codec !== 'h264' && frame.codec !== 'h265' || !Buffer.isBuffer(frame.data))) return false
  const op = !frame ? Op.END : frame.codec === 'h264' ? Op.H264 : Op.HEVC
  const size = frame?.data.length ?? 0
  const ptsNs = Math.round((frame?.ptsMs ?? 0) * 1e6)
  if (frame && (!size || size > maxPicture || !(Math.abs(ptsNs) < 2 ** 63))) return false
  const header = Media.encode(Media.fromObject({
    version: 1, session: request.session, device: request.device, op, size, completed,
    ptsNs: String(ptsNs), dtsNs: String(ptsNs),
  })).finish()
  if (header.length > maxHeader || socket.writableLength + 4 + header.length + size > maxBuffered) return false

  const prefix = Buffer.allocUnsafe(4 + header.length)
  prefix.writeUInt32BE(header.length)
  prefix.set(header, 4)
  // Queue one header and its immutable Annex B payload synchronously. No
  // other camera can interleave, and the large buffer needs no JS copy.
  socket.cork()
  socket.write(prefix)
  if (frame) socket.write(frame.data)
  socket.uncork()
  return true
}

// The optional second socket carries only video and stream lifecycle commands.
// Alias resolution happens entirely inside the worker. The serial never goes
// on the wire, even if an SDK error includes it.
export async function serveMedia(socket: Socket, aliases: ReadonlyMap<string, string>,
                                 signal: AbortSignal, stream: Stream, trace?: (session: string) => Trace): Promise<void> {
  const pulls = new Map<string, Pull>()
  const close = () => {
    socket.destroy()
    for (const { controller } of pulls.values()) controller.abort()
  }
  function end(request: Request, completed = false) {
    if (!write(socket, request, undefined, completed)) close()
  }
  function command(request: Request) {
    const { device, session, op } = request
    if (request.version !== 1 || !device || session === '0' || request.size !== 0 ||
        (op !== Op.WAKE && op !== Op.STOP && op !== Op.ATTACH)) {
      close()
      return
    }
    const active = pulls.get(device)
    if (op === Op.STOP) {
      if (active?.session === session) active.controller.abort()
      else if (active?.next?.session === session) {
        active.next.trace?.('stopped')
        active.next = undefined
      }
      return
    }
    if (active?.session === session || active?.next?.session === session) return
    const serial = aliases.get(device)
    if (!serial || op !== Op.WAKE) return end(request)
    request.trace ??= trace?.(session)
    request.trace?.('wake')
    if (active) {
      // STOP returns to the host before the SDK finishes closing. Reserve
      // one cancelable successor without delaying commands for other cameras.
      if (!active.controller.signal.aborted || active.next) {
        request.trace?.('failed')
        return end(request)
      }
      active.next = request
      return
    }

    const controller = new AbortController()
    let completed = false
    const done = Promise.resolve().then(async () => {
      if (controller.signal.aborted) return
      try {
        await stream(serial, controller.signal, frame => {
          if (controller.signal.aborted) return
          // Never silently drop a reference picture. Terminate this pull so
          // the next one can start with a fresh random access point.
          if (!write(socket, request, frame)) {
            controller.abort()
            end(request)
          } else request.trace?.('first-packet')
        }, request.trace)
        completed = true
      } catch { /* Report SDK failure as END for this session only. */ }
    }).finally(() => {
      request.trace?.(controller.signal.aborted ? 'stopped' : completed ? 'ended' : 'failed')
      const next = pulls.get(device)?.next
      pulls.delete(device)
      if (!controller.signal.aborted) {
        controller.abort()
        end(request, completed)
      }
      if (next && !signal.aborted && !socket.destroyed && !socket.readableEnded) command(next)
    })
    pulls.set(device, { session, controller, done })
  }

  signal.addEventListener('abort', close, { once: true })
  try {
    if (signal.aborted) return
    let pending = Buffer.alloc(0)
    for await (const chunk of socket) {
      pending = pending.length ? Buffer.concat([pending, chunk]) : chunk
      while (pending.length >= 4 && !socket.destroyed) {
        const length = pending.readUInt32BE()
        if (!length || length > maxHeader) return
        if (pending.length < length + 4) break
        const header = Media.decode(pending.subarray(4, length + 4))
        pending = pending.subarray(length + 4)
        command(Media.toObject(header, { longs: String, defaults: true }) as Request)
      }
    }
  } catch { /* A failed or malformed link ends this worker. */ }
  finally {
    signal.removeEventListener('abort', close)
    close()
    await Promise.allSettled([...pulls.values()].map(pull => pull.done))
  }
}
