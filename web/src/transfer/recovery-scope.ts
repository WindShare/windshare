import { bytesToHex, concatBytes, encodeUint64 } from '../crypto/bytes'
import type { Suite02CapabilityLink } from '../crypto/suite02-link'
import { defaultCryptoRuntime } from '../crypto/webcrypto'
import { canonicalRelayEndpoint } from '../network/contracts/relay-endpoint'
import type { ShareEndEvidence } from '../receiver/recovery-failure'

/** Opaque, immutable hints from the creating link. They never restrict where a task can resume. */
export interface RecoveryScope {
  readonly share: string
  readonly candidates: readonly string[]
}

export type ShareStopEvidence = Exclude<ShareEndEvidence, 'share-replaced'>
export interface CheckpointScopes {
  readonly current: RecoveryScope | undefined
  readonly original: RecoveryScope | undefined
}

export type CheckpointDecision =
  | { readonly action: 'retire'; readonly reason: ShareStopEvidence }
  | { readonly action: 'retain'; readonly reason: 'share-mismatch'; readonly evidence: ShareStopEvidence }
  | {
    readonly action: 'retain'
    readonly evidence: 'all-relays-stopped'
    readonly reason: 'original-scope-missing' | 'link-scope-missing' | 'original-relays-not-covered'
  }

const text = new TextEncoder()
const domain = text.encode('windshare/receive/recovery-scope\0\x01')

// Keep the framing and endpoint identity identical to receivecontract.NewRecoveryScope.
// An alias stays an alias even when the directory has already resolved it from cache.
export async function deriveRecoveryScope(link: Suite02CapabilityLink): Promise<RecoveryScope> {
  const { subtle } = defaultCryptoRuntime()
  const key = await subtle.importKey('raw', link.readSecret, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const token = async (kind: 'share' | 'relay' | 'alias', value = new Uint8Array()) => {
    const tag = text.encode(kind)
    const record = concatBytes([domain, link.pkHash, encodeUint64(tag.length), tag, value])
    return bytesToHex(new Uint8Array(await subtle.sign('HMAC', key, record)))
  }
  const [share, ...candidates] = await Promise.all([
    token('share'),
    ...link.relays.map(async relay => token('relay', (await canonicalRelayEndpoint(relay)).relayIdentity)),
    ...link.nodeAliases.map(alias => token('alias', text.encode(alias))),
  ])
  return Object.freeze({ share, candidates: Object.freeze([...new Set(candidates)].sort()) })
}

/** The caller verifies the joined descriptor, or the capability fingerprint before admission.
 * A legacy task can still be identified by an authenticated sender, but its original routes
 * cannot be reconstructed from the link used to reopen it. */
export function checkpointDecision(evidence: ShareStopEvidence, scopes?: CheckpointScopes): CheckpointDecision {
  const current = scopes?.current
  const original = scopes?.original
  if (original !== undefined && current !== undefined && original?.share !== current.share) {
    return { action: 'retain', reason: 'share-mismatch', evidence }
  }
  if (evidence === 'all-relays-stopped') {
    if (!original || !Array.isArray(original.candidates) || original.candidates.length === 0) {
      return { action: 'retain', evidence, reason: 'original-scope-missing' }
    }
    if (!current) return { action: 'retain', evidence, reason: 'link-scope-missing' }
    if (!original.candidates.every(candidate => current.candidates.includes(candidate))) {
      return { action: 'retain', evidence, reason: 'original-relays-not-covered' }
    }
  }
  return { action: 'retire', reason: evidence }
}
