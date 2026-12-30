import { createCipheriv, createDecipheriv, createHash, randomBytes } from 'node:crypto'
import { closeSync, lstatSync, mkdirSync, openSync, readFileSync, realpathSync, statSync } from 'node:fs'
import { join, sep } from 'node:path'
import { DatabaseSync } from 'node:sqlite'

export type Account = { name: string; country: string; stateDir: string; encryptionKeyFile: string }
export type State = { openudid: string; identity?: string; devices: Record<string, string>; session?: unknown }
export type Vault = { state: State; save(): Promise<void>; close(): Promise<void> }

const messages = {
  key: 'Mount a separate 32-byte encryption key outside the account state directory.',
  missing: 'No saved session. Pair this account first.',
  locked: 'Account state is in use. Stop the other worker before pairing.',
  invalid: 'Cannot authenticate saved state. Check the account, country and original encryption key.',
  storage: 'Cannot access private account storage. Check directory permissions and free space.',
  closed: 'Account storage has been closed.',
}

export class VaultError extends Error {
  readonly code: keyof typeof messages
  constructor(code: keyof typeof messages) {
    super(messages[code])
    this.code = code
  }
}

// A mounted Kubernetes Secret can be a symlink. Check its resolved target.
function readKey(path: string, dir: string): Buffer {
  try {
    const target = realpathSync(path)
    const stat = statSync(target)
    if (target.startsWith(dir + sep) || !stat.isFile() || stat.size !== 32) throw new VaultError('key')
    const key = readFileSync(target)
    if (key.length === 32) return key
  } catch { /* Never include filesystem paths in diagnostics. */ }
  throw new VaultError('key')
}

// SQLite supplies crash-safe updates and a process lock that is released even
// after SIGKILL. Only the sealed envelope reaches the database or its journal.
function lock(path: string, create: boolean): DatabaseSync {
  if (create) {
    try { closeSync(openSync(path, 'wx', 0o600)) }
    catch (err) { if ((err as NodeJS.ErrnoException).code !== 'EEXIST') throw err }
  }
  const file = lstatSync(path, { throwIfNoEntry: false })
  if (!file) throw new VaultError('missing')
  if (!file.isFile() || file.nlink !== 1 || (file.mode & 0o077)) throw new VaultError('storage')
  const db = new DatabaseSync(path, { timeout: 0 })
  try {
    db.exec('PRAGMA trusted_schema=OFF; PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE')
    return db
  } catch (err) {
    db.close()
    throw err
  }
}

function load(db: DatabaseSync, create: boolean, key: Buffer, aad: Buffer, keyId: string): State {
  if (!db.prepare('SELECT name FROM sqlite_schema LIMIT 1').get()) {
    if (!create) throw new VaultError('missing')
    return { openudid: randomBytes(8).toString('hex'), devices: Object.create(null) }
  }
  try {
    const row = db.prepare('SELECT * FROM vault WHERE id = 1').get()
    if (row?.version !== 1 || row.keyId !== keyId || !(row.nonce instanceof Uint8Array) ||
        row.nonce.length !== 12 || !(row.tag instanceof Uint8Array) || row.tag.length !== 16 ||
        !(row.payload instanceof Uint8Array)) throw new VaultError('invalid')
    const decipher = createDecipheriv('aes-256-gcm', key, row.nonce, { authTagLength: 16 })
    decipher.setAAD(aad)
    decipher.setAuthTag(row.tag)
    const plain = Buffer.concat([decipher.update(row.payload), decipher.final()])
    const state: State = JSON.parse(plain.toString())
    if (!/^[a-f0-9]{16}$/.test(state.openudid) || !state.devices || typeof state.devices !== 'object' ||
        Array.isArray(state.devices) || Object.values(state.devices).some(value => typeof value !== 'string')) {
      throw new VaultError('invalid')
    }
    state.devices = Object.assign(Object.create(null), state.devices)
    return state
  } catch { throw new VaultError('invalid') }
}

// Pairing can initialize storage, but neither opening nor closing a vault saves
// any account state. A failed challenge must not overwrite a working session.
export async function openVault(account: Account, create: boolean): Promise<Vault> {
  let db: DatabaseSync | undefined
  let key: Buffer | undefined
  try {
    if (create) mkdirSync(account.stateDir, { mode: 0o700, recursive: true })
    const dir = realpathSync(account.stateDir)
    key = readKey(account.encryptionKeyFile, dir)
    db = lock(join(dir, 'state.sqlite'), create)
    const keyId = createHash('sha256').update(key).digest('hex').slice(0, 16)
    const aad = Buffer.from(JSON.stringify(['rosetta/eufy', 1, keyId, account.name, account.country]))
    const state = load(db, create, key, aad, keyId)
    db.exec(`CREATE TABLE IF NOT EXISTS vault (
      id INTEGER PRIMARY KEY, version INTEGER, keyId TEXT, nonce BLOB, tag BLOB, payload BLOB)`)

    return {
      state,
      async save() {
        if (!db || !key) throw new VaultError('closed')
        try {
          const nonce = randomBytes(12)
          const cipher = createCipheriv('aes-256-gcm', key, nonce)
          cipher.setAAD(aad)
          const sealed = Buffer.concat([cipher.update(JSON.stringify(state)), cipher.final()])
          db.prepare('INSERT OR REPLACE INTO vault VALUES (1, 1, ?, ?, ?, ?)')
            .run(keyId, nonce, cipher.getAuthTag(), sealed)
          // EXCLUSIVE locking_mode retains the file lock across commits.
          db.exec('COMMIT; BEGIN EXCLUSIVE')
        } catch { throw new VaultError('storage') }
      },
      async close() {
        key?.fill(0)
        key = undefined
        db?.close()
        db = undefined
      },
    }
  } catch (err) {
    key?.fill(0)
    db?.close()
    if (err instanceof VaultError) throw err
    if ((err as NodeJS.ErrnoException).code === 'ENOENT' && !create) throw new VaultError('missing')
    const { errcode } = err as { errcode?: number }
    if (errcode === 5 || errcode === 6) throw new VaultError('locked')
    if (errcode === 11 || errcode === 26) throw new VaultError('invalid')
    throw new VaultError('storage')
  }
}
