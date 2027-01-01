import { canonicalNetworkHostname } from './network-host'

const ASCII_HOST_ESCAPE = /%[0-7][0-9A-Fa-f]/u
const INVALID_PERCENT_ENCODING = /%(?![0-9A-Fa-f]{2})/u

// Go's unicode.IsSpace includes U+0085. Both parsers also reject a copied BOM.
const FORBIDDEN_WHITESPACE = /[\p{White_Space}\uFEFF]/u

function validateRawPath(path: string): void {
  if (INVALID_PERCENT_ENCODING.test(path)) {
    throw new TypeError('service base path contains an invalid percent escape')
  }
  for (const segment of path.split('/')) {
    let decoded: string
    try {
      decoded = decodeURIComponent(segment)
    } catch (cause) {
      throw new TypeError('service base path is not valid UTF-8', { cause })
    }
    if (decoded === '.' || decoded === '..') {
      throw new TypeError('service base path must not contain dot segments')
    }
  }
}

function validateSpelling(raw: string): void {
  if (
    raw.length === 0 ||
    FORBIDDEN_WHITESPACE.test(raw) ||
    raw.includes('\\') ||
    raw.includes('#')
  ) {
    throw new TypeError('service base spelling is invalid')
  }
  for (let index = 0; index < raw.length; index += 1) {
    const unit = raw.charCodeAt(index)
    if (unit <= 0x1f || unit === 0x7f) {
      throw new TypeError('service base contains a control byte')
    }
  }
}

function rawUrlParts(raw: string): { readonly authority: string; readonly path: string; readonly query: string } {
  const schemeEnd = raw.indexOf('://')
  if (schemeEnd <= 0 || !/^[A-Za-z][A-Za-z0-9+.-]*$/u.test(raw.slice(0, schemeEnd))) {
    throw new TypeError('service base must be an absolute authority URL')
  }
  const authorityStart = schemeEnd + 3
  const pathStart = raw.indexOf('/', authorityStart)
  const queryStart = raw.indexOf('?', authorityStart)
  let authorityEnd = raw.length
  if (pathStart !== -1) authorityEnd = pathStart
  if (queryStart !== -1) authorityEnd = Math.min(authorityEnd, queryStart)
  const authority = raw.slice(authorityStart, authorityEnd)
  if (authority.length === 0 || authority.endsWith(':') || queryStart === raw.length - 1) {
    throw new TypeError('service base must contain an authority without an empty port or query marker')
  }
  if (authority.includes('@')) {
    throw new TypeError('service base must not contain userinfo')
  }
  // Go accepts escaped UTF-8 in internationalized names, but never escaped
  // ASCII. Leave UTF-8 decoding and IDNA validation to the URL parser.
  if (ASCII_HOST_ESCAPE.test(authority)) {
    throw new TypeError('service host must not contain escaped ASCII')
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
    throw new TypeError('service base URL is invalid')
  }
}

function canonicalScheme(protocol: string): 'ws' | 'wss' {
  switch (protocol.toLowerCase()) {
    case 'http:':
    case 'ws:':
      return 'ws'
    case 'https:':
    case 'wss:':
      return 'wss'
    default:
      throw new TypeError('service base scheme is unsupported')
  }
}

export function parseWebSocketBase(raw: string) {
  validateSpelling(raw)
  const rawParts = rawUrlParts(raw)
  validateRawPath(rawParts.path)
  const parsed = parseURL(raw)
  const scheme = canonicalScheme(parsed.protocol)
  if (parsed.port === '0') throw new TypeError('Invalid service port')
  const hostname = canonicalNetworkHostname(rawParts.authority, parsed)
  const host = parsed.port === '' ? hostname : `${hostname}:${parsed.port}`
  return { scheme, hostname, host, path: parsed.pathname, query: rawParts.query }
}
