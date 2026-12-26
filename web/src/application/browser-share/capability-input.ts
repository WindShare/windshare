import { encodeBase64Url } from '../../crypto/bytes'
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
export async function capabilityInputFingerprint(input: string, pageUrl: string): Promise<string | undefined> {
  let capability: Suite02CapabilityLink | undefined
  let encoded: Uint8Array<ArrayBuffer> | undefined
  try {
    capability = await capabilityFromInput(input, pageUrl)
    // Alternate frontends can spell the same relay as an origin or an explicit
    // WebSocket URL. Changing admission credentials must still start a new join.
    const endpoints = capability.relays.map(canonicalRelayDialEndpoint)
    encoded = TEXT_ENCODER.encode(JSON.stringify([
      capability.suite, encodeBase64Url(capability.readSecret), encodeBase64Url(capability.pkHash), endpoints, capability.nodeAliases,
    ]))
    return encodeBase64Url(await sha256(encoded))
  } catch {
    // Invalid input still goes through the gateway's normal diagnostic boundary.
    return undefined
  } finally {
    capability?.readSecret.fill(0)
    encoded?.fill(0)
  }
}
