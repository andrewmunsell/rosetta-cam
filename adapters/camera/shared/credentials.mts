// Shared by account workers. Only workers open account files. Vendor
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
function isObject(value: unknown): value is Fields {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

// Projected secrets are symlinks. Open their resolved target once and check
// the descriptor before reading. Never forward parser or filesystem errors.
function readDocument(file: string, stateDir: string): unknown {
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

export type AccountSources = { credentialsFile?: string; devicesFile?: string; deviceIds?: string }
type Devices = Record<string, string>
type Saved = { identity?: string; devices: Devices; session?: unknown }

export function readCredentials<T>(file: string, stateDir: string, decode: (fields: Fields) => T): T {
  try {
    const fields = readDocument(file, stateDir)
    if (isObject(fields)) return decode(fields)
  } catch { /* Neither validation nor parsing errors may expose credentials. */ }
  throw new CredentialsError('credentials_invalid')
}

// The host serializes inline IDs as a map, or passes a mount path. Never
// merge the two, and never infer an assignment from inventory order.
export function readDevices(source: AccountSources, stateDir: string, aliases: string[]): Devices {
  try {
    const { deviceIds, devicesFile } = source
    if ((deviceIds === undefined) === (devicesFile === undefined)) throw new Error()
    const input: unknown = deviceIds === undefined ? readDocument(devicesFile!, stateDir) : JSON.parse(deviceIds)
    if (!isObject(input) || !aliases.length || Object.keys(input).length !== aliases.length) throw new Error()
    const devices: Devices = Object.create(null)
    const used = new Set<string>()
    for (const alias of aliases) {
      const id = input[alias]
      if (!Object.hasOwn(input, alias) || typeof id !== 'string' || !id || id.trim() !== id || used.has(id)) {
        throw new Error()
      }
      used.add(id)
      devices[alias] = id
    }
    return devices
  } catch { throw new CredentialsError('credentials_devices') }
}

export function sameDevices(saved: Devices, requested: Devices): boolean {
  return Object.keys(saved).length === Object.keys(requested).length &&
    Object.entries(requested).every(([alias, id]) => saved[alias] === id)
}

// A remap may use an existing session. Only commit a new session if its
// entire camera selection is valid. No login fields are copied into state.
export async function bindDevices(vault: { state: Saved; save(): Promise<void> },
  devices: Devices, inventory: Iterable<string>, session: unknown, identity?: string) {
  const ids = new Set(inventory)
  if (!session) throw new CredentialsError('credentials_rejected')
  if (Object.values(devices).some(id => !ids.has(id))) throw new CredentialsError('credentials_devices')
  Object.assign(vault.state, { identity, devices, session })
  await vault.save()
}
