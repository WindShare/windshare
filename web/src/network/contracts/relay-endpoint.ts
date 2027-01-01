import { concatBytes, encodeBase64Url } from '../../crypto/bytes'
import { sha256 } from '../../crypto/digest'
import { type CryptoRuntime, defaultCryptoRuntime } from '../../crypto/webcrypto'
import { SUITE02_SHARE_ID_BYTES as RELAY_SHARE_ID_BYTES } from '../../crypto/suite02-format'
import { stripRawUrlCredentials } from '../../security/url-sanitizer'
import { canonicalNetworkHostname } from './network-host'

export const RELAY_WEBSOCKET_PATH = '/v2/ws'
export const RELAY_SHARE_ROUTE_QUERY = 'share_id'

const TEXT_ENCODER = new TextEncoder()
const RELAY_IDENTITY_DOMAIN = TEXT_ENCODER.encode('windshare/v2 relay-identity\0')
const ASCII_HOST_ESCAPE = /%[0-7][0-9A-Fa-f]/u
const INVALID_PERCENT_ENCODING = /%(?![0-9A-Fa-f]{2})/u
const QUERY_CHARACTER = /^[A-Za-z0-9\-._~!$&()*+,;=:@/?]$/u

export interface RelayEndpoint {
  readonly dialEndpoint: string
  readonly relayIdentityEndpoint: string
  readonly relayIdentity: Uint8Array<ArrayBuffer>
}

function forbiddenWhitespace(character: string | undefined): boolean {
  if (character === undefined) return false
  const codePoint = character.codePointAt(0) ?? 0
  return (
    (codePoint >= 0x09 && codePoint <= 0x0d) ||
    codePoint === 0x20 ||
    codePoint === 0x85 ||
    codePoint === 0xa0 ||
    codePoint === 0x1680 ||
    (codePoint >= 0x2000 && codePoint <= 0x200a) ||
    codePoint === 0x2028 ||
    codePoint === 0x2029 ||
    codePoint === 0x202f ||
    codePoint === 0x205f ||
    codePoint === 0x3000 ||
    codePoint === 0xfeff
  )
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

function validateRawPath(path: string): void {
  if (INVALID_PERCENT_ENCODING.test(path)) {
    throw new TypeError('v2 relay base path contains an invalid percent escape')
  }
  for (const segment of path.split('/')) {
    let decoded: string
    try {
      decoded = decodeURIComponent(segment)
    } catch (cause) {
      throw new TypeError('v2 relay base path is not valid UTF-8', { cause })
    }
    if (decoded === '.' || decoded === '..') {
      throw new TypeError('v2 relay base path must not contain dot segments')
    }
  }
}

function validateSpelling(raw: string): void {
  const characters = Array.from(raw)
  if (
    raw.length === 0 ||
    characters.some(forbiddenWhitespace) ||
    raw.includes('\\') ||
    raw.includes('#')
  ) {
    throw new TypeError('v2 relay base spelling is invalid')
  }
  for (let index = 0; index < raw.length; index += 1) {
    const unit = raw.charCodeAt(index)
    if (unit <= 0x1f || unit === 0x7f) {
      throw new TypeError('v2 relay base contains a control byte')
    }
  }
}

function rawUrlParts(raw: string): { readonly authority: string; readonly path: string; readonly query: string } {
  const schemeEnd = raw.indexOf('://')
  if (schemeEnd <= 0 || !/^[A-Za-z][A-Za-z0-9+.-]*$/u.test(raw.slice(0, schemeEnd))) {
    throw new TypeError('v2 relay base must be an absolute authority URL')
  }
  const authorityStart = schemeEnd + 3
  const pathStart = raw.indexOf('/', authorityStart)
  const queryStart = raw.indexOf('?', authorityStart)
  let authorityEnd = raw.length
  if (pathStart !== -1) authorityEnd = pathStart
  if (queryStart !== -1) authorityEnd = Math.min(authorityEnd, queryStart)
  const authority = raw.slice(authorityStart, authorityEnd)
  if (authority.length === 0 || authority.endsWith(':') || queryStart === raw.length - 1) {
    throw new TypeError('v2 relay base must contain an authority without an empty port or query marker')
  }
  if (authority.includes('@')) {
    throw new TypeError('v2 relay base must not contain userinfo')
  }
  // Go accepts escaped UTF-8 in internationalized names, but never escaped
  // ASCII. Leave UTF-8 decoding and IDNA validation to the URL parser.
  if (ASCII_HOST_ESCAPE.test(authority)) {
    throw new TypeError('v2 relay host must not contain escaped ASCII')
  }
  let path = ''
  if (pathStart !== -1 && (queryStart === -1 || pathStart < queryStart)) {
    const pathEnd = queryStart === -1 ? raw.length : queryStart
    path = raw.slice(pathStart, pathEnd)
  }
  const query = queryStart === -1 ? '' : raw.slice(queryStart + 1)
  return { authority, path, query }
}

function parseURL(raw: string): URL {
  try {
    return new URL(raw)
  } catch {
    // Browser errors may echo the entire admission query.
    throw new TypeError('v2 relay base URL is invalid')
  }
}

function canonicalScheme(protocol: string): 'ws' | 'wss' {
  let scheme: 'ws' | 'wss'
  switch (protocol.toLowerCase()) {
    case 'http:':
    case 'ws:':
      scheme = 'ws'
      break
    case 'https:':
    case 'wss:':
      scheme = 'wss'
      break
    default:
      throw new TypeError('v2 relay base scheme is unsupported')
  }
  return scheme
}

function canonicalAddress(raw: string): {
  readonly dial: string
  readonly identity: string
} {
  validateSpelling(raw)
  const rawParts = rawUrlParts(raw)
  validateRawPath(rawParts.path)
  validateQuery(rawParts.query)
  const parsed = parseURL(raw)
  const scheme = canonicalScheme(parsed.protocol)
  if (parsed.port === '0') throw new TypeError('Invalid relay port')
  const hostname = canonicalNetworkHostname(rawParts.authority, parsed)
  const host = parsed.port === '' ? hostname : `${hostname}:${parsed.port}`
  const escapedPath = parsed.pathname.endsWith('/')
    ? parsed.pathname.slice(0, -1)
    : parsed.pathname
  const identity = `${scheme}://${host}${escapedPath}${RELAY_WEBSOCKET_PATH}`
  const dial = rawParts.query === '' ? identity : `${identity}?${rawParts.query}`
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
