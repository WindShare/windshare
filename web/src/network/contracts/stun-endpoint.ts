import { canonicalNetworkHostname, isIPv4Literal } from './network-host'

// Only bracketed IPv6 literals contain colons. URL parsing would erase an
// empty or default port before we could reject it as part of a hostname.
const ICE_HOSTNAME = /^(?:\[[a-fA-F0-9:.]+\]|[^:\s\p{Cc}%\\/?#@]+)$/u

export class STUNTarget {
  // ICE pools rely on the constructor deriving the family from the canonical URL.
  declare private readonly canonicalTarget: void
  readonly url: string
  readonly family: 'ipv4' | 'ipv6' | 'any'

  constructor(raw: string) {
    const match = /^stun:(.+):(\d+)$/u.exec(raw)
    const port = Number(match?.[2])
    if (!match || port < 1 || port > 65535 || !Number.isInteger(port)) throw new TypeError('Invalid STUN endpoint')
    // IPv4-mapped IPv6 literals lose their brackets during host normalization.
    const host = canonicalICEHost(match[1]!)
    this.url = `stun:${host}:${port}`
    if (host.startsWith('[')) this.family = 'ipv6'
    else this.family = isIPv4Literal(host) ? 'ipv4' : 'any'
    Object.freeze(this)
  }
}

export function canonicalSTUN(raw: string): string {
  return new STUNTarget(raw).url
}

export function canonicalICEHost(rawHostname: string): string {
  if (!ICE_HOSTNAME.test(rawHostname)) throw new TypeError('Invalid ICE host')
  return canonicalNetworkHostname(rawHostname, new URL(`https://${rawHostname}`))
}
