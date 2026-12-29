import { canonicalNetworkHostname, isIPv4Literal } from './network-host'

export class STUNTarget {
  // ICE pools rely on the constructor deriving the family from the canonical URL.
  declare private readonly canonicalTarget: void
  readonly url: string
  readonly family: 'ipv4' | 'ipv6' | 'any'

  constructor(raw: string) {
    const match = /^stun:(\[[a-fA-F0-9:.]+\]|[^:]+):(\d+)$/u.exec(raw)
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

export function canonicalICEHost(authority: string): string {
  // URL parsing can discard credentials, delimiters and trailing control characters.
  if (/[\s\p{Cc}%\\/?#@]/u.test(authority)) throw new TypeError('Invalid ICE host')
  return canonicalNetworkHostname(authority, new URL(`https://${authority}`))
}
