const IPV4_OCTET_PATTERN = /^(?:0|[1-9]\d{0,2})$/
const IPV6_HEXTET_PATTERN = /^[0-9a-f]{1,4}$/

function parseIpv4ToHextets(raw: string): readonly [number, number] | null {
  const parts = raw.split('.')
  if (parts.length !== 4) return null
  const octets: number[] = []
  for (const part of parts) {
    if (!IPV4_OCTET_PATTERN.test(part)) return null
    const value = Number(part)
    if (value > 255) return null
    octets.push(value)
  }
  const [a, b, c, d] = octets as [number, number, number, number]
  return [(a << 8) | b, (c << 8) | d]
}

function parseIpv6Segment(segment: string): number[] | null {
  if (segment.length === 0) return []
  const parts = segment.split(':')
  const values: number[] = []
  for (let i = 0; i < parts.length; i += 1) {
    const part = parts[i] ?? ''
    if (i === parts.length - 1 && part.includes('.')) {
      const embedded = parseIpv4ToHextets(part)
      if (embedded === null) return null
      values.push(embedded[0], embedded[1])
      continue
    }
    if (!IPV6_HEXTET_PATTERN.test(part)) return null
    values.push(Number.parseInt(part, 16))
  }
  return values
}

function parseIpv6Hextets(raw: string): number[] | null {
  const halves = raw.toLowerCase().split('::')
  if (halves.length > 2) return null

  const left = parseIpv6Segment(halves[0] ?? '')
  if (left === null) return null

  if (halves.length === 1) {
    return left.length === 8 ? left : null
  }
  // Embedded IPv4 notation is only legal at the end of an IPv6 address.
  if (halves[0]?.includes('.')) return null

  const right = parseIpv6Segment(halves[1] ?? '')
  if (right === null) return null

  const missing = 8 - left.length - right.length
  if (missing < 1) return null
  return [...left, ...Array<number>(missing).fill(0), ...right]
}

function isIpv4MappedIpv6(groups: readonly number[]): boolean {
  return groups[0] === 0
    && groups[1] === 0
    && groups[2] === 0
    && groups[3] === 0
    && groups[4] === 0
    && groups[5] === 0xffff
}

function address(raw: string): string | null {
  if (!raw.includes(':')) return parseIpv4ToHextets(raw) === null ? null : raw
  const groups = parseIpv6Hextets(raw)
  if (!groups) return null
  if (isIpv4MappedIpv6(groups)) {
    const hi = groups[6] ?? 0
    const lo = groups[7] ?? 0
    return `${hi >> 8}.${hi & 0xff}.${lo >> 8}.${lo & 0xff}`
  }
  return groups.map(group => group.toString(16).padStart(4, '0')).join(':')
}

function bucket(ip: string): string {
  return ip.includes(':') ? ip.split(':', 4).join(':') + '::/64' : ip
}

export function normalizeClientIp(raw: string): string | null {
  const ip = address(raw)
  return ip === null ? null : bucket(ip)
}

export type RequestSourceRejectionReason =
  | 'invalid_trusted_proxy_config'
  | 'proxy_source_missing'
  | 'invalid_peer_address'
  | 'invalid_forwarded_address'

export type Source =
  | { readonly ok: true; readonly key: string }
  | {
    readonly ok: false
    readonly status: 400 | 503
    readonly error: string
    readonly reason: RequestSourceRejectionReason
  }

export function requestSource(request: Request, trusted = ''): Source {
  const raw = request.headers.get('CF-Connecting-IP')
  if (raw === null) return { ok: true, key: 'unknown' }
  const peer = address(raw)
  if (peer === null) {
    return { ok: false, status: 400, error: 'invalid_source_address', reason: 'invalid_peer_address' }
  }
  const proxies = trusted.split(',').map(ip => ip.trim()).filter(Boolean).map(address)
  if (proxies.includes(null)) {
    return { ok: false, status: 503, error: 'service_unavailable', reason: 'invalid_trusted_proxy_config' }
  }
  if (!proxies.includes(peer)) return { ok: true, key: bucket(peer) }

  // Exact peer identity must be established before folding client IPv6 host bits into a bucket.
  const forwarded = request.headers.get('X-Windshare-Source-Ip')
  if (forwarded === null) {
    return { ok: false, status: 503, error: 'proxy_source_missing', reason: 'proxy_source_missing' }
  }
  const key = normalizeClientIp(forwarded)
  return key === null
    ? { ok: false, status: 400, error: 'invalid_source_address', reason: 'invalid_forwarded_address' }
    : { ok: true, key }
}
