import { STUNTarget } from '../../network/contracts/stun-endpoint'

export const ENDPOINTS_PER_PROFILE = 2
export const ENDPOINTS_PER_WAVE = 4
export const MAXIMUM_CATALOG_ENDPOINTS = 512
export const ENDPOINT_FAILURE_COOLDOWN_MS = 30_000
export const PROFILE_SUCCESS_AGE_MS = 15 * 60 * 1000

export interface ICEEndpoint {
 readonly id: string
 readonly url: string
 readonly region: string
 readonly failureDomain: string
 readonly provider: string
 readonly family: STUNTarget['family']
 readonly trust: 'reviewed' | 'local' | 'unreviewed'
 readonly priority: number
 readonly enabled: boolean
}

/** The first attempt may wait for local trust checks, never for a remote refresh. */
export type ICEEndpointSource = ICEEndpointPool | {
 readonly localVerification: Promise<void>
 readonly current: () => ICEEndpointPool
}

export type CatalogEndpoint = Omit<ICEEndpoint, 'url' | 'family'> & { readonly target: STUNTarget }

function normalizeEndpoint(entry: ICEEndpoint | CatalogEndpoint): ICEEndpoint {
 if ('target' in entry) {
  const { target, ...metadata } = entry
  if (!(target instanceof STUNTarget)) throw new TypeError('Invalid ICE catalog target')
  return Object.freeze({ ...metadata, url: target.url, family: target.family })
 }
 const target = new STUNTarget(entry.url)
 const family = entry.family === 'any' ? target.family : entry.family
 if (!['ipv4', 'ipv6', 'any'].includes(family) || (target.family !== 'any' && target.family !== family)) {
  throw new TypeError('Invalid ICE endpoint address family')
 }
 return Object.freeze({ ...entry, url: target.url, family })
}

function uniqueTargets(entries: readonly ICEEndpoint[]): readonly ICEEndpoint[] {
 const byURL = new Map<string, ICEEndpoint>()
 for (const entry of entries) {
  const current = byURL.get(entry.url)
  if (!current || preferredSource(entry, current)) byURL.set(entry.url, entry)
 }
 return Object.freeze(byURL.size === entries.length ? entries : [...byURL.values()])
}

function preferredSource(a: ICEEndpoint, b: ICEEndpoint): boolean {
 if (a.enabled !== b.enabled) return a.enabled
 if (a.trust !== b.trust) return trustRank(a.trust) > trustRank(b.trust)
 return a.priority > b.priority
}

// Only trusted build/deployment/local configuration can supply endpoints.
// Each network view has one policy per URL, even for split-family DNS aliases.
export class ICEEndpointPool {
 /** Complete normalized configuration, including aliases and disabled entries. */
 readonly endpoints: readonly ICEEndpoint[]
 readonly #dualStack: readonly ICEEndpoint[]
 readonly #ipv4: readonly ICEEndpoint[]
 readonly #ipv6: readonly ICEEndpoint[]
 constructor(entries: readonly (ICEEndpoint | CatalogEndpoint)[] = []) {
  const seen = new Set<string>()
  if (entries.length > MAXIMUM_CATALOG_ENDPOINTS) throw new Error('invalid trusted ICE endpoint configuration')
  const normalized = entries.map(endpoint => {
   if (!endpoint.id || seen.has(endpoint.id) ||
    !['reviewed', 'local', 'unreviewed'].includes(endpoint.trust) ||
    (endpoint.enabled && endpoint.trust === 'unreviewed') || !Number.isInteger(endpoint.priority) || endpoint.priority < 0) {
    throw new Error('invalid trusted ICE endpoint configuration')
   }
   seen.add(endpoint.id)
   return normalizeEndpoint(endpoint)
  })
  this.endpoints = Object.freeze(normalized)
  this.#dualStack = uniqueTargets(normalized)
  this.#ipv4 = normalized.some(entry => entry.family === 'ipv6')
   ? uniqueTargets(normalized.filter(entry => entry.family !== 'ipv6')) : this.#dualStack
  this.#ipv6 = normalized.some(entry => entry.family === 'ipv4')
   ? uniqueTargets(normalized.filter(entry => entry.family !== 'ipv4')) : this.#dualStack
  Object.freeze(this)
 }
 forFamilies({ ipv4, ipv6 }: Pick<SelectionRequest, 'ipv4' | 'ipv6'>): readonly ICEEndpoint[] {
  if (ipv4 && ipv6) return this.#dualStack
  if (ipv4) return this.#ipv4
  return ipv6 ? this.#ipv6 : []
 }
}

export type SelectionRequest = {
 readonly networkGenerationID: string
 readonly waveID: string
 readonly sequence: number
 readonly nowMs: number
 readonly ipv4: boolean
 readonly ipv6: boolean
} & (
 | { readonly usedURLs: readonly string[]; readonly usedFailureDomains?: readonly string[] }
 | { readonly reuseURLs: readonly string[] }
)
export interface GenerationFacts {
 readonly networkGenerationID: string
 readonly endpoints: readonly { readonly url: string; readonly failedUntilMs: number }[]
 readonly profiles: readonly { readonly profileID: string; readonly serverReflexiveProduced: boolean; readonly urls: readonly string[]; readonly observedAtMs: number }[]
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
function eligibleTargets(pool: ICEEndpointPool, request: SelectionRequest, blocked: ReadonlySet<string>): ICEEndpoint[] {
 const available = pool.forFamilies(request).filter(endpoint => endpoint.enabled && !blocked.has(endpoint.url))
 if ('reuseURLs' in request) return available.filter(endpoint => request.reuseURLs.includes(endpoint.url))
 return available.filter(endpoint => !endpoint.failureDomain || !request.usedFailureDomains?.includes(endpoint.failureDomain))
}

function recentSuccesses(facts: GenerationFacts | undefined, nowMs: number): ReadonlySet<string> {
 const successful = new Set<string>()
 for (const profile of facts?.profiles ?? []) {
  const age = nowMs - profile.observedAtMs
  if (!profile.serverReflexiveProduced || age < 0 || age > PROFILE_SUCCESS_AGE_MS) continue
  for (const url of profile.urls) successful.add(url)
 }
 return successful
}

export function selectAttemptProfile(pool: ICEEndpointPool, request: SelectionRequest, facts?: GenerationFacts): AttemptICEProfile {
 const blocked = new Set('usedURLs' in request ? request.usedURLs : [])
 const remaining = Math.min(ENDPOINTS_PER_PROFILE, Math.max(0, ENDPOINTS_PER_WAVE - blocked.size))
 const seed = request.networkGenerationID + '|' + request.waveID
 const current = facts?.networkGenerationID === request.networkGenerationID ? facts : undefined
 const successful = recentSuccesses(current, request.nowMs)
 for (const fact of current?.endpoints ?? []) if (request.nowMs < fact.failedUntilMs) blocked.add(fact.url)
 const candidates = eligibleTargets(pool, request, blocked)
 candidates.sort((a, b) => {
  // A reflexive candidate belongs to a whole profile. It cannot promote a member's trust.
  if (a.trust !== b.trust) return trustRank(b.trust) - trustRank(a.trust)
  if (successful.has(a.url) !== successful.has(b.url)) return successful.has(a.url) ? -1 : 1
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
 const tier = candidates[0]!.trust
 let index = 0
 let best = -1
 for (let i = 0; i < candidates.length; i++) {
  const endpoint = candidates[i]!
  if (endpoint.trust !== tier) break
  const score = (endpoint.provider && endpoint.provider !== first.provider ? 4 : 0) + (endpoint.failureDomain && endpoint.failureDomain !== first.failureDomain ? 2 : 0) +
   (endpoint.region && endpoint.region !== first.region ? 1 : 0)
  if (score > best) { index = i; best = score }
 }
 return index
}
