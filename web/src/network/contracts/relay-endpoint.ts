import punycode from 'punycode/punycode.js'

import { concatBytes, encodeBase64Url } from '../../crypto/bytes'
import { sha256 } from '../../crypto/digest'
import { type CryptoRuntime, defaultCryptoRuntime } from '../../crypto/webcrypto'
import { SUITE02_SHARE_ID_BYTES as RELAY_SHARE_ID_BYTES } from '../../crypto/suite02-link'
import { stripRawUrlCredentials } from '../../security/url-sanitizer'

export const RELAY_WEBSOCKET_PATH = '/v2/ws'
export const RELAY_SHARE_ROUTE_QUERY = 'share_id'

const TEXT_ENCODER = new TextEncoder()
const RELAY_IDENTITY_DOMAIN = TEXT_ENCODER.encode('windshare/v2 relay-identity\0')
const PUNYCODE_PREFIX = 'xn--'
const INVALID_PERCENT_ENCODING = /%(?![0-9A-Fa-f]{2})/u
const QUERY_CHARACTER = /^[A-Za-z0-9\-._~!$&()*+,;=:@/?]$/u
const IPV4_LITERAL = /^\d+\.\d+\.\d+\.\d+$/u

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

function validALabel(label: string): boolean {
  // Some URL runtimes accept invalid ASCII A-labels. Decode first so their
  // Unicode validation runs, then require the same authenticated host identity.
  try {
    const unicode = punycode.decode(label.slice(PUNYCODE_PREFIX.length))
    return new URL(`https://${unicode}`).hostname === label
  } catch {
    return false
  }
}

function validDNSName(hostname: string): boolean {
  const name = hostname.endsWith('.') ? hostname.slice(0, -1) : hostname
  if (name.length === 0 || name.length > 253) return false
  for (const label of name.split('.')) {
    if (
      label.length === 0 ||
      label.length > 63 ||
      label.startsWith('-') ||
      label.endsWith('-') ||
      (label.length > 3 && label.slice(2, 4) === '--' && !label.startsWith(PUNYCODE_PREFIX)) ||
      !/^[a-z0-9-]+$/u.test(label) ||
      (label.startsWith(PUNYCODE_PREFIX) && !validALabel(label))
    ) {
      return false
    }
  }
  return true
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
  if (authority.includes('%')) {
    throw new TypeError('v2 relay host must not contain percent escapes')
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
  let parsed: URL
  try {
    parsed = new URL(raw)
  } catch (cause) {
    throw new TypeError('v2 relay base URL is invalid', { cause })
  }
  if (parsed.username !== '' || parsed.password !== '') {
    throw new TypeError('v2 relay base must not contain userinfo')
  }
  return parsed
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

export function canonicalNetworkHost(parsed: URL): string {
  const hostname = parsed.hostname.toLowerCase()
  const unbracketed = hostname.startsWith('[') && hostname.endsWith(']')
    ? hostname.slice(1, -1)
    : hostname
  const isIPv6 = unbracketed.includes(':')
  const isIPv4 = IPV4_LITERAL.test(unbracketed)
  if (
    Array.from(unbracketed).some((character) => character.charCodeAt(0) >= 0x80) ||
    (!isIPv4 && !isIPv6 && !validDNSName(unbracketed))
  ) {
    throw new TypeError('v2 relay host is invalid')
  }
  const port = parsed.port
  if (port === '0') throw new TypeError('Invalid relay port')
  const mapped = /^::ffff:([a-f\d]+):([a-f\d]+)$/u.exec(unbracketed)
  if (mapped) {
    const high = Number.parseInt(mapped[1]!, 16), low = Number.parseInt(mapped[2]!, 16)
    return [high >>> 8, high & 255, low >>> 8, low & 255].join('.') + (port ? ':' + port : '')
  }
  const address = isIPv6 ? `[${unbracketed}]` : unbracketed
  const portSuffix = port === '' ? '' : ':' + port
  return address + portSuffix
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
  // WHATWG URL parsing silently rewrites shorthand, octal, hex, integer, and
  // trailing-dot IPv4 aliases; require canonical dotted-quad spelling to match
  // Go and Rust relay endpoint validation.
  if (!rawParts.authority.startsWith('[') && IPV4_LITERAL.test(parsed.hostname)) {
    const rawHost = rawParts.authority.split(':', 1)[0]
    if (rawHost !== parsed.hostname) {
      throw new TypeError('v2 relay IPv4 host must be in canonical dotted-quad form')
    }
  }
  const scheme = canonicalScheme(parsed.protocol)
  const host = canonicalNetworkHost(parsed)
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
  if (new URL(endpoint.dialEndpoint).searchParams.has(RELAY_SHARE_ROUTE_QUERY)) {
    // Even a matching value would make a deployment address share-specific.
    throw new TypeError(`v2 relay base reserves ${RELAY_SHARE_ROUTE_QUERY} for share routing`)
  }
  // Preserve admission query bytes: URLSearchParams serialization can change credentials.
  const separator = endpoint.dialEndpoint.includes('?') ? '&' : '?'
  return Object.freeze({
    ...endpoint,
    dialEndpoint: `${endpoint.dialEndpoint}${separator}${RELAY_SHARE_ROUTE_QUERY}=${route}`,
  })
}
