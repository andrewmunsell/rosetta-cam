// Only replace network calls. Session restore and push decoding run through
// the same SDK as the real worker without contacting Eufy or Google.
import { appendFileSync, existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { MegaHttpClient, PushClient, type PersistedSession } from '@mega-yfue/eufy-sdk'
import { watch, type Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'
import { runWorker } from '../src/worker.ts'
import type { Stream } from '../src/media.ts'

const [, , stateDir, encryptionKeyFile, mode] = process.argv
const vault = await openVault({ name: 'home', country: 'US', stateDir, encryptionKeyFile }, true)
const cloud: PersistedSession = {
  userId: 'fixture', accountUserId: 'fixture', authToken: 'token', region: 'us-pr', countryCode: 'US',
  openudid: vault.state.openudid, shareKey: '00'.repeat(16), keyIdent: 'key', tokenExpiresAt: 0, savedAt: 1,
}
vault.state.session = { cloud }
vault.state.devices.yard = 'fake-serial'
await vault.save()
await vault.close()

const transport: Transport = {
  cloud(config) {
    const client = new MegaHttpClient(config)
    client.post = async <T>() => ({} as T)
    return client
  },
  async register() {
    return { fid: 'fixture', androidId: '1', securityToken: 'token', fcmToken: 'fcm', createdAt: 1 }
  },
  push(creds) {
    const client = new PushClient(creds)
    client.connect = () => {
      client.emit('connect')
      const timer = setInterval(() => {
        if (!existsSync(join(stateDir, '..', 'trigger'))) return
        clearInterval(timer)
        client.emit('push', {
          stationSn: 'base', deviceSn: 'fake-serial', eventType: 3101,
          payload: { unique_id: 'motion-id' }, raw: { payload: { event_time: String(Date.now()) } },
        })
      }, 10)
      client.close = () => { clearInterval(timer) }
    }
    return client
  },
}

// Use the same serial as the synthetic push. Keep sending a real HEVC IDR
// until the proxy releases the stream or the camera ends it first.
const stream: Stream = async (serial, signal, emit) => {
  if (serial !== 'fake-serial') throw new Error('incorrect device selected')
  const log = join(stateDir, '..', 'calls')
  const data = readFileSync(join(stateDir, '..', 'frame.hevc'))
  appendFileSync(log, 'start\n')
  await new Promise<void>(resolve => {
    let ptsMs = 0
    const stop = () => {
      clearInterval(timer)
      signal.removeEventListener('abort', stop)
      appendFileSync(log, 'stop\n')
      resolve()
    }
    const timer = setInterval(() => {
      emit({ codec: 'h265', data, ptsMs })
      ptsMs += 100
      if (mode === 'finish' && ptsMs >= 1500) stop()
    }, 100)
    signal.addEventListener('abort', stop, { once: true })
  })
}

await runWorker((account, session, signal, emit) => watch(account, session, signal, emit, transport), stream)
