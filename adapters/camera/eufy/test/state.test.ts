import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { once } from 'node:events'
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import test, { type TestContext } from 'node:test'
import { type Account, openVault } from '../src/state.ts'

function fixture(t: TestContext): Account {
  const root = mkdtempSync(join(tmpdir(), 'rosetta-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const encryptionKeyFile = join(root, 'key')
  writeFileSync(join(root, 'key.target'), randomBytes(32), { mode: 0o600 })
  symlinkSync('key.target', encryptionKeyFile)
  return { name: 'home', country: 'US', stateDir: join(root, 'home'), encryptionKeyFile }
}

test('only explicit saves persist the device identity, aliases and session', async t => {
  const account = fixture(t)
  await assert.rejects(openVault(account, false), { code: 'missing' })
  const canceled = await openVault(account, true)
  await canceled.close()
  await assert.rejects(openVault(account, false), { code: 'missing' })
  const vault = await openVault(account, true)
  const id = vault.state.openudid
  assert.match(id, /^[0-9a-f]{16}$/)
  assert.notEqual(id, canceled.state.openudid)
  vault.state.devices.yard = 'camera-serial'
  vault.state.session = { authToken: 'sensitive-token' }
  await vault.save()
  const file = join(account.stateDir, 'state.sqlite')
  assert.equal(statSync(file).mode & 0o777, 0o600)
  const previous = readFileSync(file)
  await vault.save()
  assert.notDeepEqual(readFileSync(file), previous)
  for (const name of readdirSync(account.stateDir)) {
    const data = readFileSync(join(account.stateDir, name))
    for (const secret of [id, 'camera-serial', 'sensitive-token']) assert.equal(data.includes(secret), false)
  }
  vault.state.session = undefined
  await vault.close()
  await vault.close()
  await assert.rejects(vault.save(), { code: 'closed' })
  const saved = await openVault(account, false)
  assert.equal(saved.state.openudid, id)
  assert.equal(saved.state.devices.yard, 'camera-serial')
  assert.deepEqual(saved.state.session, { authToken: 'sensitive-token' })
  await saved.close()
})

test('wrong keys, renamed accounts, tampering and unsafe paths fail closed', async t => {
  const account = fixture(t)
  const vault = await openVault(account, true)
  await vault.save()
  await vault.close()
  const file = join(account.stateDir, 'state.sqlite')
  const original = readFileSync(file)
  const otherKey = account.encryptionKeyFile + '.other'
  writeFileSync(otherKey, randomBytes(32))
  for (const change of [{ name: 'other' }, { country: 'CA' }, { encryptionKeyFile: otherKey }]) {
    await assert.rejects(openVault({ ...account, ...change }, true), { code: 'invalid' })
    assert.deepEqual(readFileSync(file), original)
  }
  writeFileSync(otherKey, randomBytes(31))
  await assert.rejects(openVault({ ...account, encryptionKeyFile: otherKey }, true), { code: 'key' })
  const inside = join(account.stateDir, 'bad-key')
  writeFileSync(inside, randomBytes(32))
  await assert.rejects(openVault({ ...account, encryptionKeyFile: inside }, true), { code: 'key' })
  const db = new DatabaseSync(file)
  db.exec('UPDATE vault SET tag = randomblob(16)')
  db.close()
  const damaged = readFileSync(file)
  await assert.rejects(openVault(account, true), { code: 'invalid' })
  assert.deepEqual(readFileSync(file), damaged)
})

test('a crashed writer releases its lock and keeps the last complete save', { timeout: 10_000 }, async t => {
  const account = fixture(t)
  const src = new URL('../src/state.ts', import.meta.url)
  const child = spawn(process.execPath, ['--input-type=module', '-e', `
    import { openVault } from '${src.href}'
    const writer = await openVault(JSON.parse(process.argv[1]), true)
    writer.state.devices.yard = '1234'
    await writer.save()
    console.log('ready')
    setInterval(() => {}, 1000)
  `, JSON.stringify(account)])
  t.after(() => { child.kill('SIGKILL') })
  await once(child.stdout, 'data')
  await assert.rejects(openVault(account, true), { code: 'locked' })
  const done = once(child, 'exit')
  child.kill('SIGKILL')
  await done
  const recovered = await openVault(account, false)
  assert.equal(recovered.state.devices.yard, '1234')
  await recovered.close()
})
