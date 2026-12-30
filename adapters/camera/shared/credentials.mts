// Shared by account workers. The host sees only a file reference. Vendor
// adapters supply the credential schema and translate inventory to opaque IDs.
import { closeSync, constants, fstatSync, openSync, readSync, realpathSync } from 'node:fs'
import { relative, sep } from 'node:path'

type Failure = 'credentials_invalid' | 'credentials_devices' | 'credentials_challenge' | 'credentials_rejected'

export class CredentialsError extends Error {
  readonly code: Failure
  constructor(code: Failure) {
    super(code)
    this.code = code
  }
}

export type Fields = Record<string, unknown>
export function isObject(value: unknown): value is Fields {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

// Projected secrets are symlinks. Open their resolved target once and check
// the descriptor before reading. Never forward parser or filesystem errors.
function readSecret(file: string, stateDir: string): unknown {
  const limit = 64 * 1024
  const target = realpathSync(file)
  const rel = relative(realpathSync(stateDir), target)
  if (!rel.startsWith('..' + sep)) throw new CredentialsError('credentials_invalid')
  const fd = openSync(target, constants.O_RDONLY | constants.O_NONBLOCK | constants.O_NOFOLLOW)
  try {
    const info = fstatSync(fd)
    if (!info.isFile() || info.size < 1 || info.size > limit) throw new CredentialsError('credentials_invalid')
    const bytes = Buffer.alloc(info.size + 1)
    try {
      let n = 0
      while (n < bytes.length) {
        const count = readSync(fd, bytes, n, bytes.length - n, null)
        if (!count) break
        n += count
      }
      if (n !== info.size) throw new CredentialsError('credentials_invalid')
      return JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(bytes.subarray(0, n)))
    } finally { bytes.fill(0) }
  } finally { closeSync(fd) }
}

type Provisioning<T> = { identity: string; credentials: T; devices: Record<string, string> }
type Saved = { identity?: string; devices: Record<string, string>; session?: unknown }

export function readCredentials<T>(file: string, stateDir: string, aliases: string[],
  decode: (fields: Fields) => { identity: string; credentials: T }): Provisioning<T> {
  try {
    const doc = readSecret(file, stateDir)
    if (!isObject(doc) || !isObject(doc.credentials) || !isObject(doc.devices) ||
        Object.keys(doc).length !== 2) throw new CredentialsError('credentials_invalid')
    const devices: Record<string, string> = Object.create(null)
    const used = new Set<string>()
    for (const alias of aliases) {
      const id = doc.devices[alias]
      if (!Object.hasOwn(doc.devices, alias) || typeof id !== 'string' || !id || id.trim() !== id || used.has(id)) {
        throw new CredentialsError('credentials_devices')
      }
      used.add(id)
      devices[alias] = id
    }
    if (!aliases.length || used.size !== Object.keys(doc.devices).length) throw new CredentialsError('credentials_devices')
    return { ...decode(doc.credentials), devices }
  } catch (error) {
    if (error instanceof CredentialsError) throw error
    throw new CredentialsError('credentials_invalid')
  }
}

export function matchesAccount(saved: Saved, requested: Provisioning<unknown>): boolean {
  return !!saved.session && saved.identity === requested.identity &&
    Object.keys(saved.devices).length === Object.keys(requested.devices).length &&
    Object.entries(requested.devices).every(([alias, id]) => saved.devices[alias] === id)
}

// Only persist a complete, verified binding. Never copy the credential
// document into the vault or fall back to an old camera after a failed remap.
export async function provisionAccount<T>(vault: { state: Saved; save(): Promise<void> },
  request: Provisioning<T>, login: (credentials: T) => Promise<{ session: unknown; ids: Set<string> }>) {
  const { session, ids } = await login(request.credentials)
  if (!session) throw new CredentialsError('credentials_rejected')
  if (Object.values(request.devices).some(id => !ids.has(id))) throw new CredentialsError('credentials_devices')
  const { identity, devices } = request
  Object.assign(vault.state, { identity, devices, session })
  await vault.save()
}
