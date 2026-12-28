import { canonicalSTUN } from '../../network/contracts/stun-endpoint'

export const ENDPOINTS_PER_PROFILE = 2
export const ENDPOINTS_PER_WAVE = 4
export const MAXIMUM_CATALOG_ENDPOINTS = 512
export const ENDPOINT_FAILURE_COOLDOWN_MS = 30_000
export const PROFILE_SUCCESS_AGE_MS = 15 * 60 * 1000

const IPV4_LITERAL = /^\d+\.\d+\.\d+\.\d+$/

export interface ICEEndpoint {
 readonly id: string
 readonly url: string
 readonly region: string
 readonly failureDomain: string
 readonly provider: string
 readonly family: 'ipv4' | 'ipv6' | 'any'
 readonly trust: 'reviewed' | 'local' | 'unreviewed'
 readonly priority: number
 readonly enabled: boolean
}

/** The first attempt may wait for local trust checks, never for a remote refresh. */
export type ICEEndpointSource = ICEEndpointPool | {
 readonly localVerification: Promise<void>
 readonly current: () => ICEEndpointPool
}

export interface NormalizedICETarget {
 readonly url: string
 readonly family: ICEEndpoint['family']
}

// Canonicalizes a STUN URL and restricts IP literals to their matching family.
export function normalizeICEEndpointTarget(
 rawURL: string,
 family: ICEEndpoint['family'],
): NormalizedICETarget | undefined {
 if (family !== 'ipv4' && family !== 'ipv6' && family !== 'any') return undefined
 let url: string
 try {
  url = canonicalSTUN(rawURL)
 } catch {
  return undefined
 }
 const authority = url.slice('stun:'.length)
 const host = authority.slice(0, authority.lastIndexOf(':'))
 if (host.startsWith('[') && host.endsWith(']')) {
  if (family === 'ipv4') return undefined
  return { url, family: 'ipv6' }
 }
 if (IPV4_LITERAL.test(host)) {
  if (family === 'ipv6') return undefined
  return { url, family: 'ipv4' }
 }
 return { url, family }
}

// The caller is the trusted build/deployment/local configuration boundary.
// Never construct this directory from signaling or capability link data.
export class ICEEndpointPool {
 readonly endpoints: readonly ICEEndpoint[]
 constructor(entries: readonly ICEEndpoint[] = []) {
  const seen = new Set<string>()
  if (entries.length > MAXIMUM_CATALOG_ENDPOINTS) throw new Error('invalid trusted ICE endpoint configuration')
  this.endpoints = Object.freeze(entries.map(endpoint => {
   const target = normalizeICEEndpointTarget(endpoint.url, endpoint.family)
   if (!endpoint.id || seen.has(endpoint.id) || !target ||
    !['reviewed', 'local', 'unreviewed'].includes(endpoint.trust) ||
    (endpoint.enabled && endpoint.trust === 'unreviewed') || !Number.isInteger(endpoint.priority) || endpoint.priority < 0) {
    throw new Error('invalid trusted ICE endpoint configuration')
   }
   seen.add(endpoint.id)
   return Object.freeze({ ...endpoint, url: target.url, family: target.family })
  }))
 }
}

export interface SelectionRequest {
 readonly networkGenerationID: string
 readonly waveID: string
 readonly sequence: number
 readonly nowMs: number
 readonly usedEndpointIDs: readonly string[]
 readonly usedFailureDomains?: readonly string[]
 readonly ipv4: boolean
 readonly ipv6: boolean
}
export interface GenerationFacts {
 readonly networkGenerationID: string
 readonly endpoints: readonly { readonly endpointID: string; readonly failedUntilMs: number }[]
  readonly profiles?: readonly { readonly profileID: string; readonly serverReflexiveProduced: boolean; readonly endpointIDs: readonly string[]; readonly observedAtMs: number }[]
}
export interface AttemptICEProfile {
 readonly id: string
 readonly networkGenerationID: string
 readonly endpointIDs: readonly string[]
 readonly failureDomains: readonly string[]
 readonly urls: readonly string[]
}
export function policyHash(value: string): number {
 let hash = 0x811c9dc5
 for (const byte of new TextEncoder().encode(value)) hash = Math.imul(hash ^ byte, 0x01000193)
 return hash >>> 0
}
export function selectAttemptProfile(pool: ICEEndpointPool, request: SelectionRequest, facts?: GenerationFacts): AttemptICEProfile {
 const used = new Set(request.usedEndpointIDs)
 const domains = new Set((request.usedFailureDomains ?? []).filter(Boolean))
 const remaining = Math.min(ENDPOINTS_PER_PROFILE, Math.max(0, ENDPOINTS_PER_WAVE - used.size))
 const seed = request.networkGenerationID + '|' + request.waveID
 const candidates = pool.endpoints.filter(endpoint => endpoint.enabled && !used.has(endpoint.id) &&
  (request.ipv4 || request.ipv6) && (endpoint.family !== 'ipv4' || request.ipv4) &&
  (endpoint.family !== 'ipv6' || request.ipv6) && (!endpoint.failureDomain || !domains.has(endpoint.failureDomain)) &&
  !(facts?.networkGenerationID === request.networkGenerationID && facts.endpoints.some(fact => fact.endpointID === endpoint.id && request.nowMs < fact.failedUntilMs)))
 candidates.sort((a, b) => {
  const successfulMember = (id: string) => facts?.networkGenerationID === request.networkGenerationID && facts.profiles?.some(profile =>
   profile.serverReflexiveProduced && profile.observedAtMs <= request.nowMs && request.nowMs - profile.observedAtMs <= PROFILE_SUCCESS_AGE_MS && profile.endpointIDs.includes(id)) === true
  if (successfulMember(a.id) !== successfulMember(b.id)) return successfulMember(a.id) ? -1 : 1
  if (a.trust !== b.trust) return trustRank(b.trust) - trustRank(a.trust)
  if (a.priority !== b.priority) return b.priority - a.priority
  return policyHash(seed + '|' + a.id) - policyHash(seed + '|' + b.id) || (a.id < b.id ? -1 : 1)
 })
 const selected: ICEEndpoint[] = []
 while (candidates.length && selected.length < remaining) {
  selected.push(candidates.splice(diverseEndpointIndex(candidates, selected[0]), 1)[0]!)
 }
 const endpointIDs = Object.freeze(selected.map(endpoint => endpoint.id))
 return Object.freeze({
  id: 'ice-' + policyHash(seed + '|' + request.sequence + '|' + endpointIDs.join(',')).toString(16).padStart(8, '0'),
  networkGenerationID: request.networkGenerationID,
  endpointIDs,
  failureDomains: Object.freeze(selected.map(endpoint => endpoint.failureDomain)),
  urls: Object.freeze(selected.map(endpoint => endpoint.url)),
 })
}

function trustRank(trust: ICEEndpoint['trust']): number {
 switch (trust) {
  case 'reviewed': return 2
  case 'local': return 1
  default: return 0
 }
}

function diverseEndpointIndex(candidates: readonly ICEEndpoint[], first: ICEEndpoint | undefined): number {
 if (!first) return 0
 const minimumTrust = trustRank(candidates[0]!.trust)
 let index = 0
 let best = -1
 for (let i = 0; i < candidates.length; i++) {
  const endpoint = candidates[i]!
  if (trustRank(endpoint.trust) < minimumTrust) continue
  const score = (endpoint.provider && endpoint.provider !== first.provider ? 4 : 0) + (endpoint.failureDomain && endpoint.failureDomain !== first.failureDomain ? 2 : 0) +
   (endpoint.region && endpoint.region !== first.region ? 1 : 0)
  if (score > best) { index = i; best = score }
 }
 return index
}
