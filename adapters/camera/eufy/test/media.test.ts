import assert from 'node:assert/strict'
import { once } from 'node:events'
import type { Socket } from 'node:net'
import { duplexPair, PassThrough } from 'node:stream'
import { test, type TestContext } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { fileURLToPath } from 'node:url'
import protobuf from 'protobufjs'
import { serveMedia, type Stream } from '../src/media.ts'
import { LiveLog, startTrace } from '../src/trace.ts'

const schema = protobuf.loadSync(fileURLToPath(
  new URL('../../../../internal/worker/wire/worker.proto', import.meta.url)))
const Media = schema.lookupType('rosetta.worker.v1.Media')
const Op = Media.lookupEnum('Op').values
const aliases = new Map([['yard', 'serial-a'], ['gate', 'serial-b']])
const timeout = 3000

function command(device: string, session: string, op: number, version = 1) {
  const data = Media.encode(Media.fromObject({ device, session, op, version })).finish()
  const header = Buffer.alloc(4)
  header.writeUInt32BE(data.length)
  return Buffer.concat([header, data])
}

function fixture(t: TestContext, stream: Stream, trace?: typeof startTrace) {
  const [host, worker] = duplexPair()
  const parent = new AbortController()
  const done = serveMedia(worker as Socket, aliases, parent.signal, stream, trace)
  t.after(async () => {
    parent.abort()
    host.destroy()
    await done
  })
  async function read(length: number): Promise<Buffer> {
    if (!length) return Buffer.alloc(0)
    for (;;) {
      const bytes = host.read(length)
      if (bytes) return bytes
      await once(host, 'readable')
    }
  }
  async function receive() {
    const length = (await read(4)).readUInt32BE()
    const msg = Media.toObject(Media.decode(await read(length)), { longs: String, defaults: true })
    assert.equal(msg.version, 1)
    return { device: msg.device, session: msg.session, op: msg.op, completed: msg.completed,
      pts: msg.ptsNs, dts: msg.dtsNs, data: await read(msg.size) }
  }
  return { host, receive, parent, done }
}

test('wake diagnostics allow only the local session, elapsed time and first occurrence of known stages',
  { timeout }, async t => {
    const output = new PassThrough()
    const { host, receive } = fixture(t, async (_, __, emit, trace) => {
      const log = new LiveLog()
      const detail = { phase: 'first-keyframe', source: 'private', waitedMs: -42, raw: 'secret' }
      log.logger.debug('[live] start trace', detail)
      log.mark = trace
      log.logger.warn('camera error', detail)
      log.logger.debug('[live] start trace', { ...detail, phase: 'private' })
      log.logger.debug('wrong message', { phase: 'session-connected' })
      for (let i = 0; i < 2; i++) {
        log.logger.debug('[live] start trace', detail)
        emit({ codec: 'h264', data: Buffer.from([1]) })
      }
    }, session => startTrace(session, output))
    host.write(command('yard', '42', Op.WAKE))
    for (const op of [Op.H264, Op.H264, Op.END]) assert.equal((await receive()).op, op)
    const lines = output.read().toString().trim().split('\n')
    assert.equal(lines.length, 4)
    for (const [i, stage] of ['wake', 'first-keyframe', 'first-packet', 'ended'].entries()) {
      assert.match(lines[i], new RegExp('^RC1 42 ' + stage + ' [0-9]+$'))
    }
  })

test('fragmented requests preserve aliases, 64-bit session IDs and both frame types', { timeout }, async t => {
  const active = new Map<string, AbortSignal>()
  const id = '18446744073709551615'
  const data = Buffer.from([0, 0, 1, 0x65, 0xaa])
  const { host, receive, done } = fixture(t, async (serial, signal, emit) => {
    active.set(serial, signal)
    emit({ codec: serial === 'serial-a' ? 'h264' : 'h265', data, ptsMs: 12.5 })
    await once(signal, 'abort')
  })
  const open = command('yard', id, Op.WAKE)
  host.write(open.subarray(0, 2))
  await setImmediate()
  host.write(open.subarray(2, 7))
  await setImmediate()
  assert.equal(active.size, 0)
  host.write(Buffer.concat([open.subarray(7), command('gate', '2', Op.WAKE)]))
  assert.deepEqual(await receive(), { device: 'yard', session: id, op: Op.H264, completed: false, pts: '12500000', dts: '12500000', data })
  assert.deepEqual(await receive(), { device: 'gate', session: '2', op: Op.HEVC, completed: false, pts: '12500000', dts: '12500000', data })
  host.write(Buffer.concat([command('yard', '2', Op.STOP), command('gate', '2', Op.STOP)]))
  await setImmediate()
  assert.equal(active.get('serial-b')?.aborted, true)
  assert.equal(active.get('serial-a')?.aborted, false)
  host.end()
  await done
  assert.equal(active.get('serial-a')?.aborted, true)
})

test('unknown aliases, passive attach and overlapping sessions never start a stream', { timeout }, async t => {
  const calls: string[] = []
  const { host, receive } = fixture(t, async (serial, signal) => {
    calls.push(serial)
    await once(signal, 'abort')
  })
  host.write(Buffer.concat([
    command('other', '1', Op.WAKE), command('yard', '2', Op.ATTACH),
    command('yard', '3', Op.WAKE), command('yard', '3', Op.WAKE), command('yard', '4', Op.WAKE),
  ]))
  for (const session of ['1', '2', '4']) {
    const msg = await receive()
    assert.equal(msg.op, Op.END)
    assert.equal(msg.completed, false)
    assert.equal(msg.session, session)
  }
  assert.deepEqual(calls, ['serial-a'])
})

test('normal source completion follows the final frame with a clean END', { timeout }, async t => {
  const { host, receive } = fixture(t, async (_serial, _signal, emit) => {
    emit({ codec: 'h264', data: Buffer.from([1]) })
  })
  host.write(command('yard', '1', Op.WAKE))
  assert.equal((await receive()).op, Op.H264)
  assert.deepEqual(await receive(), {
    device: 'yard', session: '1', op: Op.END, completed: true, data: Buffer.alloc(0), pts: '0', dts: '0',
  })
})

test('STOP cancels pending startup, ignores late frames and permits a fresh wake', { timeout }, async t => {
  const ready = Promise.withResolvers<AbortSignal>()
  const late = Promise.withResolvers<void>()
  let starts = 0
  const { host, receive } = fixture(t, async (_serial, signal, emit) => {
    if (++starts === 1) {
      ready.resolve(signal)
      await late.promise
      emit({ codec: 'h264', data: Buffer.from([1]) })
    } else {
      throw new Error('private vendor details')
    }
  })
  host.write(command('yard', '1', Op.WAKE))
  const signal = await ready.promise
  host.write(command('yard', '1', Op.STOP))
  await once(signal, 'abort')
  late.resolve()
  await setImmediate()
  host.write(command('yard', '2', Op.WAKE))
  assert.deepEqual(await receive(), {
    device: 'yard', session: '2', op: Op.END, completed: false, data: Buffer.alloc(0), pts: '0', dts: '0',
  })
  assert.equal(starts, 2)
})

test('one wake waits for teardown while commands for other cameras continue', { timeout }, async t => {
  const release = Promise.withResolvers<void>()
  const order: string[] = []
  const { host, receive } = fixture(t, async (serial, signal, emit) => {
    const first = order.length === 0
    order.push('open ' + serial)
    emit({ codec: 'h264', data: Buffer.from([1]) })
    await once(signal, 'abort')
    if (first) await release.promise
    order.push('close ' + serial)
  })
  try {
    host.write(command('yard', '1', Op.WAKE))
    assert.equal((await receive()).session, '1')
    host.write(Buffer.concat([
      command('yard', '1', Op.STOP), command('yard', '2', Op.WAKE), command('yard', '2', Op.WAKE),
      command('yard', '3', Op.WAKE), command('gate', '4', Op.WAKE),
    ]))
    const refused = await receive()
    assert.equal(refused.session, '3')
    assert.equal(refused.op, Op.END)
    assert.equal((await receive()).session, '4')
    assert.deepEqual(order, ['open serial-a', 'open serial-b'])
  } finally { release.resolve() }
  const replacement = await receive()
  assert.equal(replacement.session, '2')
  assert.equal(replacement.op, Op.H264)
  assert.deepEqual(order, ['open serial-a', 'open serial-b', 'close serial-a', 'open serial-a'])
})

for (const cancel of ['STOP', 'shutdown'] as const) {
  test(cancel + ' cancels a queued wake before SDK teardown finishes', { timeout }, async t => {
    const release = Promise.withResolvers<void>()
    let starts = 0
    const { host, receive, parent, done } = fixture(t, async (_serial, signal, emit) => {
      starts++
      emit({ codec: 'h264', data: Buffer.from([1]) })
      await once(signal, 'abort')
      await release.promise
    })
    try {
      host.write(command('yard', '1', Op.WAKE))
      await receive()
      host.write(Buffer.concat([
        command('yard', '1', Op.STOP), command('yard', '2', Op.WAKE), command('other', '3', Op.WAKE),
      ]))
      assert.equal((await receive()).session, '3')
      if (cancel === 'STOP') host.write(command('yard', '2', Op.STOP))
      else parent.abort()
      await setImmediate()
    } finally { release.resolve() }
    if (cancel === 'shutdown') await done
    else await setImmediate()
    assert.equal(starts, 1)
  })
}

test('oversized or empty frames stop just the bad session', { timeout }, async t => {
  const { host, receive } = fixture(t, async (serial, signal, emit) => {
    emit({ codec: 'h264', data: Buffer.alloc(serial === 'serial-a' ? 0 : (8 << 20) + 1) })
    if (!signal.aborted) await once(signal, 'abort')
  })
  host.write(Buffer.concat([command('yard', '1', Op.WAKE), command('gate', '2', Op.WAKE)]))
  for (let i = 0; i < 2; i++) {
    const msg = await receive()
    assert.equal(msg.op, Op.END)
    assert.equal(msg.completed, false)
  }
})

test('a stalled socket bounds queued frames and aborts the stream', { timeout }, async t => {
  const stopped = Promise.withResolvers<number>()
  const { host } = fixture(t, async (_serial, signal, emit) => {
    const data = Buffer.alloc(1 << 20)
    let count = 0
    while (!signal.aborted && count < 40) {
      emit({ codec: 'h265', data })
      count++
    }
    stopped.resolve(count)
  })
  host.write(command('gate', '1', Op.WAKE))
  const total = await stopped.promise
  assert.ok(total > 1 && total <= 17)
})

test('bad command links close without waking any camera', { timeout }, async t => {
  for (const input of [Buffer.alloc(4), Buffer.from([0, 1, 0, 1]),
    command('yard', '0', Op.WAKE), command('yard', '1', Op.WAKE, 2), command('yard', '1', Op.HEVC)]) {
    let woke = false
    const { host, done } = fixture(t, async () => { woke = true })
    host.write(input)
    await done
    assert.equal(woke, false)
  }
})
