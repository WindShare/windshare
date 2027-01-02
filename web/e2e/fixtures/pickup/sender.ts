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

interface SenderRecord {
  event: string
  payload: { operation?: string, result?: string, ttl_ms?: string, reason?: string, failures?: number }
}

export async function evidence(trace: string) {
  const records = (await readSenderTrace(trace)).split('\n').filter(Boolean)
    .map(line => JSON.parse(line) as SenderRecord)
  const transport = records.filter(r => r.event === 'pairing_transport' && r.payload.result === 'ok')
  const count = (reason: string) => records.filter(r =>
    r.event === 'share_pairing' && r.payload.reason === reason).length
  const busy = (operation: string) => records.filter(r => r.event === 'pairing_transport' &&
    r.payload.operation === operation && r.payload.result === 'busy').length
  return {
    ttlMs: Number(transport.find(r => r.payload.operation === 'activated')?.payload.ttl_ms),
    renewals: transport.filter(r => r.payload.operation === 'renew').length,
    resumed: count('resumed'),
    confirmed: count('confirmed'),
    failures: Number(records.findLast(r => r.event === 'share_pairing')?.payload.failures),
    retired: count('retired'),
    rejectedRegistrations: busy('registration'),
    rejectedResumes: busy('resume'),
  }
}
