import { concatBytes, encodeBase64Url } from '../../crypto/bytes'
import { sha256 } from '../../crypto/digest'
import {
  decodeSuite02CapabilityKey,
  parseRelayHints,
  parseSuite02CapabilityLink,
  type Suite02CapabilityLink,
} from '../../crypto/suite02-link'
import { canonicalRelayDialEndpoint } from '../../network/contracts/relay-endpoint'

const TEXT_ENCODER = new TextEncoder()

export async function capabilityFromInput(input: string, pageUrl: string): Promise<Suite02CapabilityLink> {
  const trimmed = input.trim()
  if (trimmed.includes('://')) return parseSuite02CapabilityLink(trimmed)
  // A copied leading '#' is an input convenience, not part of the key format.
  const payload = trimmed.startsWith('#') ? trimmed.slice(1).trim() : trimmed
  const capability = await decodeSuite02CapabilityKey(payload)
  try {
    return Object.freeze({
      ...capability,
      ...parseRelayHints(new URL(pageUrl)),
    })
  } catch (error) {
    capability.readSecret.fill(0)
    throw error
  }
}

/** Remember equality, not another retained copy of the capability's read secret. */
export async function capabilityFingerprint(capability: Suite02CapabilityLink): Promise<string | undefined> {
  let encoded: Uint8Array<ArrayBuffer> | undefined
  try {
    // Alternate frontends can spell the same relay as an origin or an explicit
    // WebSocket URL. Changing admission credentials must still start a new join.
    const endpoints = capability.relays.map(canonicalRelayDialEndpoint)
    encoded = concatBytes([
      Uint8Array.of(capability.suite), capability.readSecret, capability.pkHash,
      TEXT_ENCODER.encode(JSON.stringify([endpoints, capability.nodeAliases])),
    ])
    return encodeBase64Url(await sha256(encoded))
  } catch {
    // A failed comparison must not prevent an otherwise valid JOIN.
    return undefined
  } finally {
    encoded?.fill(0)
  }
}
