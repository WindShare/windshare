import {
 ICEEndpointPool,
 MAXIMUM_CATALOG_ENDPOINTS,
 type CatalogEndpoint,
} from './endpoints'
import { STUNTarget } from '../../network/contracts/stun-endpoint'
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

// Provider-published fallbacks make no claim about mainland reachability.
const fallbacks: readonly CatalogEndpoint[] = [
 { id: 'shipped-google-stun', url: EXISTING_DEFAULT_STUN_SERVER, provider: 'google', failureDomain: 'google-stun' },
 { id: 'public-cloudflare-stun', url: CLOUDFLARE_STUN_SERVER, provider: 'cloudflare', failureDomain: 'cloudflare-stun' },
 { id: 'public-twilio-stun', url: TWILIO_STUN_SERVER, provider: 'twilio', failureDomain: 'twilio-stun' },
].map(({ url, ...metadata }) => ({
 ...metadata, target: new STUNTarget(url), region: '', trust: 'reviewed', priority: FALLBACK_STUN_PRIORITY, enabled: true,
}))
const defaultPool = new ICEEndpointPool(fallbacks)
const directoryPools = new WeakMap<NetworkSnapshot, ICEEndpointPool>()

export function defaultICEEndpointPool(): ICEEndpointPool {
 return defaultPool
}

export function directoryICEEndpointPool(snapshot: NetworkSnapshot | undefined): ICEEndpointPool {
 if (!snapshot) return defaultPool
 // The directory checks expiry on every read and publishes immutable snapshots.
 // Keeping the projection keyed by the snapshot cannot extend its trust lifetime.
 const cached = directoryPools.get(snapshot)
 if (cached) return cached
 const pool = buildDirectoryPool(snapshot)
 directoryPools.set(snapshot, pool)
 return pool
}

function buildDirectoryPool(snapshot: NetworkSnapshot): ICEEndpointPool {
 const entries = new Map<string, CatalogEndpoint>()
 const add = (entry: CatalogEndpoint) => {
  const url = entry.target.url
  const previous = entries.get(url)
  // Capacity limits distinct targets, so a metadata upgrade never needs a free slot.
  if (previous ? entry.priority > previous.priority : entries.size < MAXIMUM_CATALOG_ENDPOINTS) {
   entries.set(url, entry)
  }
 }
 const addSigned = (entry: Omit<CatalogEndpoint, 'id' | 'trust' | 'enabled'>) =>
  add({ ...entry, id: `directory:${entry.target.url}`, trust: 'reviewed', enabled: true })
 for (const node of snapshot.nodes) {
  if (!node.roles.includes('stun')) continue
  const priority = directoryNodeSTUNPriority(node.status)
  const failureDomain = `${node.operator}:${node.provider}:${node.region}`
  for (const target of node.stun) {
   addSigned({ target, region: node.region, provider: node.provider, failureDomain, priority })
  }
 }
 for (const endpoint of snapshot.publicSTUN) addSigned({ ...endpoint, priority: DIRECTORY_PUBLIC_STUN_PRIORITY })
 if (entries.size === 0) return defaultPool
 for (const fallback of fallbacks) add(fallback)
 return new ICEEndpointPool([...entries.values()])
}
