import type { PickupResult } from '../../application/pickup/client'
import { classifyCapabilitySubmission, isShareRouteUrl } from './location'
import { isPickupPage, pickupInput } from './pickup-input'

export type ReceiveEntry = 'portal' | 'share-recovery' | 'pickup'

export function receiveEntry(pageUrl: string): ReceiveEntry {
  if (isShareRouteUrl(pageUrl)) return 'share-recovery'
  return isPickupPage(pageUrl) ? 'pickup' : 'portal'
}

export function classifyReceiveInput(entry: ReceiveEntry, input: string) {
  if (entry !== 'share-recovery') {
    const code = pickupInput(input)
    if (code) return code
    if (entry === 'pickup') return { kind: 'malformed-code' } as const
  }
  return classifyCapabilitySubmission(input)
}

export type ReceiveOutcome =
  | 'accepted'
  | 'invalid'
  | 'failed'
  | 'requires-full-link'
  | 'ignored'
  | 'malformed-code'
  | 'invalid-code'
  | 'pickup-unavailable'
  | 'pickup-busy'
  | 'pickup-blocked'
  | 'pickup-network'
  | 'pickup-uncertain'

export function pickupOutcome(result: PickupResult): ReceiveOutcome {
  switch (result.kind) {
    case 'accepted': return 'accepted'
    case 'cancelled': return 'ignored'
    case 'blocked': return 'pickup-blocked'
    case 'restricted':
    case 'unavailable': return 'pickup-unavailable'
    case 'rejected': return 'pickup-uncertain'
    case 'failed':
      switch (result.reason) {
        case 'busy':
        case 'rateLimited': return 'pickup-busy'
        case 'unavailable': return 'invalid-code'
        default: return result.proofSent ? 'pickup-uncertain' : 'pickup-network'
      }
  }
}

/** The entry form submits intent without owning a receiver or its storage. */
export interface ReceiveCommands {
  submitReceive(input: string): ReceiveOutcome | Promise<ReceiveOutcome>
  cancelSubmission(): void
}
