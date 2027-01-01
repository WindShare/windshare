import { sha256 } from '../crypto/digest'
import { type CryptoRuntime, defaultCryptoRuntime } from '../crypto/webcrypto'
import { canonicalPairingEndpoint, type PairingEndpoint } from '../network/contracts/pairing-endpoint'
import { assertPairingSlot, type PairingSlot } from './code'

const DOMAIN = 'windshare/pairing/v1'
const encoder = new TextEncoder()

// RFC 9382 transcript order stays the same on both sides of a pickup.
export const RECEIVER_IDENTITY = `${DOMAIN}/receiver` // A
export const SENDER_IDENTITY = `${DOMAIN}/sender` // B
export const DELIVERY_DOMAIN = `${DOMAIN}/delivery`
export const RECEIPT_DOMAIN = `${DOMAIN}/receipt\0`
export const RECOVERY_DOMAIN = `${DOMAIN}/recovery\0`

export interface PairingContext {
  readonly endpoint: PairingEndpoint
  readonly slot: PairingSlot
  readonly wSalt: Uint8Array<ArrayBuffer>
  readonly confirmationAAD: Uint8Array<ArrayBuffer>
}

export async function pairingContext(
  service: string,
  slot: PairingSlot,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<PairingContext> {
  assertPairingSlot(slot)
  const endpoint = canonicalPairingEndpoint(service)
  // The three ASCII digits frame the variable-length base unambiguously.
  // Fixed-size digests keep long deployment paths within the RFC's AAD limit.
  const binding = slot + endpoint.baseURL
  const [wSalt, confirmationAAD] = await Promise.all([
    sha256(encoder.encode(`${DOMAIN}/w\0${binding}`), runtime),
    sha256(encoder.encode(`${DOMAIN}/confirmation\0${binding}`), runtime),
  ])
  return Object.freeze({
    endpoint,
    slot,
    // A retry must not inherit mutations to another attempt's byte buffers.
    get wSalt() { return wSalt.slice() },
    get confirmationAAD() { return confirmationAAD.slice() },
  })
}
