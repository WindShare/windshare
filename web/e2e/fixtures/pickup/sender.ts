import { readFile } from 'node:fs/promises'
import { PairingCode } from '../../../src/pairing/code'
import type { DirectProcess } from '../direct-process'

// A stdout chunk boundary must never be mistaken for the end of a credential.
const PICKUP_PATTERN = /^Pickup page: (.+)\r?\nPickup code: (.+)\r?\n/mu

export interface Pickup {
  readonly pickupPage: string
  readonly code: PairingCode
}

export async function readPickup(sender: DirectProcess): Promise<Pickup> {
  const [, pickupPage, code] = await sender.waitFor('stdout', PICKUP_PATTERN)
  if (!pickupPage || !code) throw new Error('Incomplete pickup publication')
  return { pickupPage, code: new PairingCode(code) }
}

export async function readSenderTrace(path: string): Promise<string> {
  const encoded = await readFile(path, 'utf8')
  // The live recorder may still be writing the last record.
  return encoded.slice(0, encoded.lastIndexOf('\n') + 1)
}
