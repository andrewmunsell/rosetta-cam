import assert from 'node:assert/strict'
import test from 'node:test'
import { displayChallenge, provision } from '../src/terminal.ts'
import type { Vault } from '../src/state.ts'

const account = { name: 'home', country: 'US', stateDir: '/data', encryptionKeyFile: '/key' }
const inventory = async () => [
  { name: 'Yard\x1b[2J\n', model: 'T123', serial: 'secret-A' },
  { name: 'Gate', model: 'T234', serial: 'secret-B' },
]

test('camera mapping is explicit, unique, opaque and saved only when complete', async () => {
  const messages: string[] = []
  let saved = 0
  const vault: Vault = {
    state: { openudid: 'fixture', devices: {} },
    async save() { saved++ }, async close() {},
  }
  await assert.rejects(provision(account, ['a', 'b', 'c'], vault, inventory))
  await assert.rejects(provision(account, ['a'], vault, inventory, async () => { throw Error() }, () => {}))
  assert.equal(saved, 0)
  const choices = ['0', '2', '2', '1']
  await provision(account, ['a', 'b'], vault, inventory, async () => choices.shift()!, msg => messages.push(msg))
  assert.equal(saved, 1)
  assert.deepEqual({ ...vault.state.devices }, { a: 'secret-B', b: 'secret-A' })
  assert.doesNotMatch(messages.join(''), /secret|\x1b|\n/)
  assert.equal(choices.length, 0)
})

test('CAPTCHA accepts only inline image bytes, never arbitrary URLs or paths', () => {
  assert.throws(() => displayChallenge('https://example.com', 80))
  const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII='
  assert.equal(displayChallenge('data:image/png;base64,' + png, 80).trimEnd().length, 0)
})
