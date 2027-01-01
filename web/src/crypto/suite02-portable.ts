import { assertNoShareRoute, canonicalRelayDialEndpoint } from '../network/contracts/relay-endpoint'
import { copyBytes, equalBytes } from './bytes'
import { CryptoError } from './errors'
import {
  decodeSuite02KeyBytes,
  MAX_RELAY_HINTS,
  SUITE02_KEY_BYTES,
  SUITE02_SHARE_ID_BYTES,
  type Suite02CapabilityLink,
  validateRelayHints,
} from './suite02-link'
import { type CryptoRuntime, defaultCryptoRuntime } from './webcrypto'

export const MAX_PORTABLE_CAPABILITY_BYTES = 16 << 10

// See core/link/portable.go. Keep this decoder outside the URL entry point so
// opening an ordinary link never loads the alternate delivery format.
const VERSION = 1
const ID_OFFSET = 1 + SUITE02_KEY_BYTES
const COUNT_OFFSET = ID_OFFSET + SUITE02_SHARE_ID_BYTES
const HEADER_BYTES = COUNT_OFFSET + 2
const LENGTH_BYTES = 2
// Preserve a leading BOM as an invalid address/alias character, as Go does.
const utf8 = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })

function invalidCapability(): CryptoError {
  return new CryptoError('malformed-link', 'Invalid portable capability')
}

function decodeRoutes(data: Uint8Array): Pick<Suite02CapabilityLink, 'relays' | 'nodeAliases'> {
  const relayCount = data[COUNT_OFFSET]!
  const count = relayCount + data[COUNT_OFFSET + 1]!
  if (count === 0 || count > MAX_RELAY_HINTS) throw invalidCapability()
  const view = new DataView(data.buffer, data.byteOffset, data.byteLength)
  const hints: string[] = []
  let offset = HEADER_BYTES
  for (let i = 0; i < count; i++) {
    if (offset + LENGTH_BYTES > data.byteLength) throw invalidCapability()
    const length = view.getUint16(offset)
    offset += LENGTH_BYTES
    if (offset + length > data.byteLength) throw invalidCapability()
    const hint = utf8.decode(data.subarray(offset, offset + length))
    if (/[|^]/u.test(hint)) throw invalidCapability()
    hints.push(hint)
    offset += length
  }
  if (offset !== data.byteLength) throw invalidCapability()
  const relays = hints.slice(0, relayCount)
  const nodeAliases = hints.slice(relayCount)
  validateRelayHints(relays, nodeAliases)
  for (const relay of relays) assertNoShareRoute(canonicalRelayDialEndpoint(relay))
  return { relays: Object.freeze(relays), nodeAliases: Object.freeze(nodeAliases) }
}

/** Consume authenticated plaintext without borrowing the delivery buffer or a page origin. */
export async function decodePortableCapability(
  data: Uint8Array,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<Suite02CapabilityLink> {
  if (data.byteLength < HEADER_BYTES || data.byteLength > MAX_PORTABLE_CAPABILITY_BYTES || data[0] !== VERSION) {
    throw invalidCapability()
  }
  let routes: Pick<Suite02CapabilityLink, 'relays' | 'nodeAliases'>
  try {
    routes = decodeRoutes(data)
  } catch {
    // A platform URL error can echo the entire admission query.
    throw invalidCapability()
  }
  const shareId = copyBytes(data.subarray(ID_OFFSET, COUNT_OFFSET))
  const key = await decodeSuite02KeyBytes(data.subarray(1, ID_OFFSET), runtime)
  if (!equalBytes(shareId, key.shareIdRaw)) {
    key.readSecret.fill(0)
    throw new CryptoError('malformed-share-id', 'Portable capability identity mismatch')
  }
  return Object.freeze({ ...key, ...routes })
}
