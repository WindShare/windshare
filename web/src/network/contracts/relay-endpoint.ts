import { concatBytes, encodeBase64Url } from '../../crypto/bytes'
import { sha256 } from '../../crypto/digest'
import { type CryptoRuntime, defaultCryptoRuntime } from '../../crypto/webcrypto'
import { SUITE02_SHARE_ID_BYTES as RELAY_SHARE_ID_BYTES } from '../../crypto/suite02-format'
import { stripRawUrlCredentials } from '../../security/url-sanitizer'
import { parseWebSocketBase } from './service-base'

export const RELAY_WEBSOCKET_PATH = '/v2/ws'
export const RELAY_SHARE_ROUTE_QUERY = 'share_id'

const TEXT_ENCODER = new TextEncoder()
const RELAY_IDENTITY_DOMAIN = TEXT_ENCODER.encode('windshare/v2 relay-identity\0')
const QUERY_CHARACTER = /^[A-Za-z0-9\-._~!$&()*+,;=:@/?]$/u

export interface RelayEndpoint {
  readonly dialEndpoint: string
  readonly relayIdentityEndpoint: string
  readonly relayIdentity: Uint8Array<ArrayBuffer>
}

function validateQuery(query: string): void {
  for (let index = 0; index < query.length; index += 1) {
    const character = query[index]!
    if (character.charCodeAt(0) >= 0x80) {
      throw new TypeError('v2 relay query must be ASCII')
    }
    if (character === '%') {
      if (
        index + 2 >= query.length ||
        !/^[0-9A-Fa-f]{2}$/u.test(query.slice(index + 1, index + 3))
      ) {
        throw new TypeError('v2 relay query contains an invalid percent escape')
      }
      index += 2
    } else if (!QUERY_CHARACTER.test(character)) {
      throw new TypeError('v2 relay query contains a forbidden character')
    }
  }
}

function canonicalAddress(raw: string): {
  readonly dial: string
  readonly identity: string
} {
  const { scheme, host, path, query } = parseWebSocketBase(raw)
  validateQuery(query)
  const escapedPath = path.endsWith('/') ? path.slice(0, -1) : path
  const identity = `${scheme}://${host}${escapedPath}${RELAY_WEBSOCKET_PATH}`
  const dial = query === '' ? identity : `${identity}?${query}`
  return { dial, identity }
}

export async function canonicalRelayEndpoint(
  raw: string,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<RelayEndpoint> {
  const canonical = canonicalAddress(raw)
  const relayIdentity = await sha256(
    concatBytes([RELAY_IDENTITY_DOMAIN, TEXT_ENCODER.encode(canonical.identity)]),
    runtime,
  )
  return Object.freeze({
    dialEndpoint: canonical.dial,
    relayIdentityEndpoint: canonical.identity,
    relayIdentity,
  })
}

/** Includes the original admission query. Keep this address out of diagnostics. */
export function canonicalRelayDialEndpoint(raw: string): string { return canonicalAddress(raw).dial }

export function canonicalRelayIdentity(raw: string): string { return canonicalAddress(raw).identity }

/**
 * Returns the canonical query-free relay identity without throwing, stripping
 * credentials from malformed or placeholder strings at diagnostic boundaries.
 */
export function safeRelayIdentity(raw: string): string {
  try {
    return canonicalRelayIdentity(raw)
  } catch {
    return stripRawUrlCredentials(raw)
  }
}

export function assertNoShareRoute(dialEndpoint: string): void {
  if (new URL(dialEndpoint).searchParams.has(RELAY_SHARE_ROUTE_QUERY)) {
    // Even a matching value would make a deployment address share-specific.
    throw new TypeError(`v2 relay base reserves ${RELAY_SHARE_ROUTE_QUERY} for share routing`)
  }
}

export async function relayEndpointForShare(
  raw: string,
  shareId: Uint8Array,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<RelayEndpoint> {
  if (shareId.byteLength !== RELAY_SHARE_ID_BYTES || !shareId.some(byte => byte !== 0)) {
    throw new TypeError('v2 relay routing share ID is invalid')
  }
  const route = encodeBase64Url(shareId)
  const endpoint = await canonicalRelayEndpoint(raw, runtime)
  assertNoShareRoute(endpoint.dialEndpoint)
  // Preserve admission query bytes: URLSearchParams serialization can change credentials.
  const separator = endpoint.dialEndpoint.includes('?') ? '&' : '?'
  return Object.freeze({
    ...endpoint,
    dialEndpoint: `${endpoint.dialEndpoint}${separator}${RELAY_SHARE_ROUTE_QUERY}=${route}`,
  })
}
