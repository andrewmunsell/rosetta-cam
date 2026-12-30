// Only replace network calls. Session restore and push decoding run through
// the same SDK as the real worker without contacting Eufy or Google.
import { existsSync } from 'node:fs'
import { join } from 'node:path'
import { MegaHttpClient, PushClient, type PersistedSession } from '@mega-yfue/eufy-sdk'
import { watch, type Transport } from '../src/sdk.ts'
import { openVault } from '../src/state.ts'
import { runWorker } from '../src/worker.ts'

const [, , stateDir, encryptionKeyFile] = process.argv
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

await runWorker((account, session, signal, emit) => watch(account, session, signal, emit, transport))
