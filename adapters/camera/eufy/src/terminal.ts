import { spawnSync } from 'node:child_process'
import { createInterface } from 'node:readline/promises'
import { Writable } from 'node:stream'
import type { Account, Vault } from './state.ts'

export type Prompt = (label: string, secret: boolean, image?: string) => Promise<string>
type Device = { serial: string; name: string; model: string }
type Login = (account: Account, vault: Vault, prompt: Prompt) => Promise<Device[]>

export class SetupError extends Error {}

// Only render the provider's challenge for the human operator. Keep the
// image out of argv, files, terminal escape sequences and remote services.
export function displayChallenge(image: string, columns: number): string {
  const raw = image.replace(/^data:image\/(png|jpe?g|webp);base64,/i, '')
  if (raw.length > 2_000_000 || !/^[A-Za-z0-9+/]+=*$/.test(raw)) {
    throw new SetupError('Unsupported CAPTCHA image.')
  }
  const width = Math.max(32, Math.min(columns - 1, 96))
  const height = 32
  const result = spawnSync('ffmpeg', [
    '-nostdin', '-loglevel', 'error', '-protocol_whitelist', 'pipe',
    '-f', 'image2pipe', '-i', 'pipe:0', '-frames:v', '1',
    '-vf', `scale=${width}:${height}`, '-pix_fmt', 'gray', '-f', 'rawvideo', 'pipe:1',
  ], { input: Buffer.from(raw, 'base64'), timeout: 5000, maxBuffer: 65536 })
  if (result.status !== 0 || result.stdout?.length !== width * height) {
    throw new SetupError('Cannot display CAPTCHA. Check the FFmpeg installation.')
  }
  // Each terminal cell displays two monochrome pixels.
  const pixels = result.stdout
  const threshold = pixels.reduce((a, b) => a + b, 0) / pixels.length
  let art = ''
  for (let y = 0; y < height; y += 2) {
    for (let x = 0; x < width; x++) {
      const i = y * width + x
      art += ' ▀▄█'[Number(pixels[i] < threshold) + 2 * Number(pixels[i + width] < threshold)]
    }
    art += '\n'
  }
  return art
}

function clean(value: string) {
  return value.replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/gu, '').slice(0, 100)
}

export async function prompt(label: string, secret: boolean, image?: string): Promise<string> {
  if (!process.stdin.isTTY || !process.stdout.isTTY) {
    throw new SetupError('Pairing requires a private interactive terminal (-it).')
  }
  if (image) process.stdout.write(displayChallenge(image, process.stdout.columns || 80))
  const sink = new Writable({ write(_chunk, _encoding, done) { done() } })
  const rl = createInterface({
    input: process.stdin, output: secret ? sink : process.stdout, terminal: true, historySize: 0,
  })
  const controller = new AbortController()
  rl.once('SIGINT', () => controller.abort())
  rl.once('close', () => controller.abort())
  try {
    if (secret) process.stdout.write(clean(label) + ' ')
    return await rl.question(secret ? '' : clean(label) + ' ', { signal: controller.signal })
  } catch {
    throw new SetupError('Pairing canceled.')
  } finally {
    rl.close()
    if (secret) process.stdout.write('\n')
  }
}

export async function provision(account: Account, aliases: string[], vault: Vault,
  login: Login, ask: Prompt = prompt, print: (message: string) => void = console.log) {
  const devices = await login(account, vault, ask)
  if (devices.length < aliases.length) {
    throw new SetupError('Too few cameras visible. Check account sharing and configured device aliases.')
  }
  print('Select each camera by number. Press Ctrl+C to cancel.')
  devices.forEach(({ name, model }, i) => print(`${i + 1}) ${clean(name)} (${clean(model)})`))
  const choices: Record<string, string> = Object.create(null)
  const selected = new Set<string>()
  for (const alias of aliases) {
    for (;;) {
      const answer = await ask(`Camera for "${alias}"?`, false)
      const camera = devices[Number(answer) - 1]
      if (/^[1-9]\d*$/.test(answer) && camera?.serial && !selected.has(camera.serial)) {
        choices[alias] = camera.serial
        selected.add(camera.serial)
        break
      }
      print('Enter an unused camera number from the list.')
    }
  }
  vault.state.devices = choices
  await vault.save()
  print(`Paired ${account.name} with ${aliases.length} camera(s). Start or restart Rosetta Cam.`)
}
