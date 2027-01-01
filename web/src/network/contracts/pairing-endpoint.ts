import { isIPv4Literal } from './network-host'
import { parseWebSocketBase } from './service-base'

export interface PairingEndpoint {
  readonly baseURL: string
  readonly senderURL: string
  readonly joinURL: string
}

function isLoopback(hostname: string): boolean {
  return hostname === 'localhost' || hostname === '[::1]' ||
    (isIPv4Literal(hostname) && hostname.startsWith('127.'))
}

function pairingMount(path: string): string {
  const decoded = decodeURIComponent(path)
  if (/%2f/iu.test(path) || decoded.includes('//') || /[\\%?#\p{Cc}]/u.test(decoded)) {
    throw new TypeError('Invalid pairing mount')
  }
  // Decode only unreserved bytes. A proxy can route ';' and '%3B' differently.
  // URL implementations also differ on literal carets and vertical bars.
  return path.replace(/\/$/u, '').replaceAll(/%[\da-f]{2}|[|^]/giu, token => {
    if (token.length === 1) return encodeURIComponent(token)
    const byte = String.fromCharCode(Number.parseInt(token.slice(1), 16))
    return /[\w.~-]/u.test(byte) ? byte : token.toUpperCase()
  })
}

/** Both roles authenticate the base URL, including its deployment mount. */
export function canonicalPairingEndpoint(raw: string): PairingEndpoint {
  // URL would silently replace an unpaired surrogate in the authenticated path.
  if (/\p{Cs}/u.test(raw)) throw new TypeError('Invalid pairing address')
  const { scheme, hostname, host, path, query } = parseWebSocketBase(raw)
  if (query !== '') throw new TypeError('Pairing does not accept a query')
  if (scheme === 'ws' && !isLoopback(hostname)) throw new TypeError('Pairing requires TLS')
  const address = `://${host}${pairingMount(path)}`
  return Object.freeze({
    baseURL: (scheme === 'wss' ? 'https' : 'http') + address,
    senderURL: `${scheme}${address}/sender`,
    joinURL: `${scheme}${address}/join`,
  })
}
