import {
 ICEEndpointPool,
 MAXIMUM_CATALOG_ENDPOINTS,
 normalizeICEEndpointTarget,
 type ICEEndpoint,
} from './endpoints'
import type { NetworkNode, NetworkSnapshot } from '../../network/contracts/node-directory'

export const EXISTING_DEFAULT_STUN_SERVER = 'stun:stun.l.google.com:19302'

export const CLOUDFLARE_STUN_SERVER = 'stun:stun.cloudflare.com:3478'
export const TWILIO_STUN_SERVER = 'stun:global.stun.twilio.com:3478'

// Static priority tiers keep healthy active directory nodes ahead of canary
// and draining nodes, signed public STUN, and embedded fallbacks, while
// allowing runtime profile success to override static order.
export const DIRECTORY_NODE_STUN_PRIORITY = 4
export const DIRECTORY_CANARY_STUN_PRIORITY = 3
export const DIRECTORY_DRAINING_STUN_PRIORITY = 2
export const DIRECTORY_PUBLIC_STUN_PRIORITY = 1
export const FALLBACK_STUN_PRIORITY = 0

function directoryNodeSTUNPriority(status: NetworkNode['status']): number {
 switch (status) {
  case 'active': return DIRECTORY_NODE_STUN_PRIORITY
  case 'canary': return DIRECTORY_CANARY_STUN_PRIORITY
  case 'draining': return DIRECTORY_DRAINING_STUN_PRIORITY
 }
}

type DirectoryEntryInput = Omit<ICEEndpoint, 'id' | 'family' | 'trust' | 'enabled'>

function addDirectoryEntry(
 entries: ICEEndpoint[],
 byURL: Map<string, number>,
 entry: DirectoryEntryInput,
): boolean {
 const target = normalizeICEEndpointTarget(entry.url, 'any')
 if (!target) {
  // Overflow cannot invalidate an already complete catalog.
  return entries.length === MAXIMUM_CATALOG_ENDPOINTS
 }
 const existing = byURL.get(target.url)
 if (existing !== undefined) {
  if (entry.priority > entries[existing]!.priority) {
   entries[existing] = {
    ...entry, id: entries[existing]!.id, url: target.url,
    family: target.family, trust: 'reviewed', enabled: true,
   }
  }
  return true
 }
 if (entries.length < MAXIMUM_CATALOG_ENDPOINTS) {
  byURL.set(target.url, entries.length)
  entries.push({
   ...entry, id: `directory:${target.url}`, url: target.url,
   family: target.family, trust: 'reviewed', enabled: true,
  })
 }
 return true
}

function addDirectoryNodeSTUN(
 entries: ICEEndpoint[],
 byURL: Map<string, number>,
 node: NetworkNode,
): boolean {
 if (!node.roles.includes('stun')) return true
 const priority = directoryNodeSTUNPriority(node.status)
 const failureDomain = `${node.operator}:${node.provider}:${node.region}`
 for (const url of node.stun) {
  if (!addDirectoryEntry(entries, byURL, {
   url, region: node.region, provider: node.provider, failureDomain, priority,
  })) {
   return false
  }
 }
 return true
}

// Provider-published fallbacks make no claim about mainland reachability.
export function defaultICEEndpointPool(): ICEEndpointPool {
 return new ICEEndpointPool([
  { id: 'shipped-google-stun', url: EXISTING_DEFAULT_STUN_SERVER, provider: 'google', failureDomain: 'google-stun' },
  { id: 'public-cloudflare-stun', url: CLOUDFLARE_STUN_SERVER, provider: 'cloudflare', failureDomain: 'cloudflare-stun' },
  { id: 'public-twilio-stun', url: TWILIO_STUN_SERVER, provider: 'twilio', failureDomain: 'twilio-stun' },
 ].map(endpoint => ({ ...endpoint, region: '', family: 'any', trust: 'reviewed', priority: FALLBACK_STUN_PRIORITY, enabled: true })))
}

// Directory entries are deduplicated canonically ahead of fallbacks so the
// highest-priority source supplies all metadata, even when the catalog is full.
export function directoryICEEndpointPool(snapshot: NetworkSnapshot | undefined): ICEEndpointPool {
 const fallbacks = defaultICEEndpointPool()
 if (!snapshot) return fallbacks
 const entries: ICEEndpoint[] = []
 const byURL = new Map<string, number>()
 for (const node of snapshot.nodes) {
  if (!addDirectoryNodeSTUN(entries, byURL, node)) return fallbacks
 }
 for (const endpoint of snapshot.publicSTUN) {
  if (!addDirectoryEntry(entries, byURL, {
   url: endpoint.url, region: endpoint.region, provider: endpoint.provider,
   failureDomain: endpoint.failureDomain, priority: DIRECTORY_PUBLIC_STUN_PRIORITY,
  })) {
   return fallbacks
  }
 }
 for (const fallback of fallbacks.endpoints) {
  if (!byURL.has(fallback.url) && entries.length < MAXIMUM_CATALOG_ENDPOINTS) {
   entries.push(fallback)
  }
 }
 return new ICEEndpointPool(entries)
}
