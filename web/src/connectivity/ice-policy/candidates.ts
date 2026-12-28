export const DEFAULT_CANDIDATE_LIMIT = 64
const MAXIMUM_CANDIDATE_BYTES = 4096
const CLASS_RESERVE = 2
const MINIMUM_RESERVED_CANDIDATE_LIMIT = 12
const RESERVED_CLASSES = ['lan', 'ipv4', 'ipv6', 'srflx', 'tcp', 'mapped'] as const

export interface CandidateDecision {
 readonly accepted: boolean
 readonly reason: 'accepted' | 'duplicate' | 'reserved' | 'budget' | 'invalid'
 readonly candidateClass: string
}
interface CandidateIdentity { key: string; candidateClass: string; dimensions: string[] }
type CandidateIP =
 | { family: 'ipv4'; octets: number[] }
 | { family: 'ipv6'; normalized: string }

// Remote signaling retains its hard limit; only locally gathered noise is pruned.
export class CandidateBudget {
 private readonly limit: number
 private sent = 0
 private readonly seen = new Set<string>()
 private readonly classes = new Map<string, number>()
 constructor(limit = DEFAULT_CANDIDATE_LIMIT) {
  this.limit = limit > 0 && limit <= DEFAULT_CANDIDATE_LIMIT ? limit : DEFAULT_CANDIDATE_LIMIT
 }
 accept(candidate: string): CandidateDecision { return this.acceptPath(candidate, false) }
 // Only native provider provenance can establish mapped origin; browsers do not guess it.
 acceptMapped(candidate: string): CandidateDecision { return this.acceptPath(candidate, true) }
 private acceptPath(candidate: string, mapped: boolean): CandidateDecision {
  const path = candidatePath(candidate)
  if (!path) return { accepted: false, reason: 'invalid', candidateClass: 'unknown' }
  if (mapped) { path.candidateClass = 'mapped'; path.dimensions.push('mapped') }
  const { key, candidateClass, dimensions } = path
  if (this.seen.has(key)) return { accepted: false, reason: 'duplicate', candidateClass }
  if (this.sent >= this.limit) return { accepted: false, reason: 'budget', candidateClass }
  const reserve = this.limit >= MINIMUM_RESERVED_CANDIDATE_LIMIT ? RESERVED_CLASSES.reduce((sum, other) =>
   sum + (dimensions.includes(other) ? 0 : Math.max(0, CLASS_RESERVE - (this.classes.get(other) ?? 0))), 0) : 0
  if (this.sent >= this.limit - reserve) return { accepted: false, reason: 'reserved', candidateClass }
  this.seen.add(key)
  this.sent++
  for (const dimension of dimensions) this.classes.set(dimension, (this.classes.get(dimension) ?? 0) + 1)
  return { accepted: true, reason: 'accepted', candidateClass }
 }
}
function candidatePath(candidate: string): CandidateIdentity | undefined {
 if (new TextEncoder().encode(candidate).length > MAXIMUM_CANDIDATE_BYTES) return
 const fields = candidate.replace(/^a=/, '').trim().split(/\s+/)
 if (fields.length < 8 || !fields[0]!.startsWith('candidate:') || fields[6] !== 'typ') return
 const protocol = fields[2]!.toLowerCase()
 const port = Number(fields[5])
 if (!['udp', 'tcp'].includes(protocol) || !/^\d+$/.test(fields[5]!) || port < 1 || port > 65535) return
 const address = fields[4]!.toLowerCase()
 const kind = fields[7]!
 if (!['host', 'srflx', 'prflx', 'relay'].includes(kind)) return
 const path = candidateClasses(address, kind, protocol)
 let tcpType = ''
 for (let i = 8; i + 1 < fields.length; i += 2) if (fields[i] === 'tcptype') tcpType = fields[i + 1]!
 return { ...path, key: [fields[1], protocol, address, fields[5], kind, tcpType].join('|') }
}
function candidateClasses(address: string, kind: string, protocol: string): Omit<CandidateIdentity, 'key'> {
 const dimensions: string[] = []
 const ip = parseCandidateIP(address)
 let candidateClass: string = ip?.family ?? 'unknown'
 if (ip) dimensions.push(ip.family)
 const local = ip ? isLocalIP(ip) : address.endsWith('.local')
 if (kind === 'host' && local) { candidateClass = 'lan'; dimensions.push('lan') }
 if (kind === 'srflx' || kind === 'prflx') { candidateClass = 'srflx'; dimensions.push('srflx') }
 if (protocol === 'tcp') { candidateClass = 'tcp'; dimensions.push('tcp') }
 return { candidateClass, dimensions }
}
function parseCandidateIP(address: string): CandidateIP | undefined {
 if (address.includes(':')) {
  const normalized = normalizedIPv6(address)
  if (normalized === undefined) return
  // Mapped addresses share the IPv4 budget and locality rules with Go's IP.To4().
  const mapped = /^::ffff:([\da-f]{1,4}):([\da-f]{1,4})$/.exec(normalized)
  if (!mapped) return { family: 'ipv6', normalized }
  const high = Number.parseInt(mapped[1]!, 16)
  const low = Number.parseInt(mapped[2]!, 16)
  return { family: 'ipv4', octets: [high >>> 8, high & 255, low >>> 8, low & 255] }
 }
 if (!/^\d+\.\d+\.\d+\.\d+$/.test(address)) return
 const segments = address.split('.')
 const octets = segments.map(Number)
 if (octets.some((octet, index) => octet > 255 || String(octet) !== segments[index])) return
 return { family: 'ipv4', octets }
}
function isLocalIP(ip: CandidateIP): boolean {
 if (ip.family === 'ipv6') return localIPv6(ip.normalized)
 const { octets } = ip
 return octets[0] === 10 || (octets[0] === 172 && octets[1]! >= 16 && octets[1]! <= 31) ||
  (octets[0] === 192 && octets[1] === 168) || (octets[0] === 169 && octets[1] === 254)
}
function localIPv6(normalized: string): boolean {
 // RFC 4193 ULA (fc00::/7) and RFC 4291 link-local (fe80::/10) always have a
 // full 4-hex-digit leading hextet after RFC 5952 canonicalization; shorter
 // leading groups like fc0::1 (0fc0::1) or fe8::1 (0fe8::1) are not local.
 return /^(?:f[cd][\da-f]{2}|fe[89ab][\da-f]):/.test(normalized)
}
function normalizedIPv6(address: string): string | undefined {
 try {
  const host = new URL('https://[' + address + ']/').hostname
  if (host.startsWith('[') && host.endsWith(']')) return host.slice(1, -1)
 } catch { return }
}
