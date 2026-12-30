import { openVault, VaultError, type Account } from './state.ts'
import { provision, SetupError } from './terminal.ts'
import { pair, PairingRequired } from './sdk.ts'

async function main() {
  if (!process.stdin.isTTY || !process.stdout.isTTY) {
    throw new SetupError('Pairing requires a private interactive terminal (-it).')
  }
  // The Go launcher passes only validated aliases, country and file paths.
  const { account, devices }: { account: Account; devices: string[] } = JSON.parse(process.argv[2])
  const vault = await openVault(account, true)
  try {
    await provision(account, devices, vault, pair)
  } finally {
    await vault.close()
  }
}

main().catch(error => {
  // Do not interpolate vendor errors, responses, identifiers or login data.
  const message = error instanceof VaultError || error instanceof SetupError ? error.message
    : error instanceof PairingRequired ? 'Eufy authentication failed. Check account region and login.'
    : 'Unable to pair. Check Eufy connectivity, account access and login.'
  console.error(message)
  process.exitCode = 1
})
