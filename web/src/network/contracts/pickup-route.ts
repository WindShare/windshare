import { canonicalPairingEndpoint } from './pairing-endpoint'

export interface PickupNetwork {
  readonly link_host: string
  readonly backup_entry: string
  readonly pairing_url?: string
}

export type PickupRoute =
  | { readonly kind: 'pinned', readonly service: string }
  | { readonly kind: 'discover', readonly origin: string, readonly mount: string, readonly url: string }

function frontendBase(raw: string): string {
  if (!/^https?:\/\//iu.test(raw)) throw new TypeError('Invalid pickup frontend')
  return canonicalPairingEndpoint(raw).baseURL
}

/** Only the document route selects a deployment. Never consult a pasted URL or its fragment. */
export function pickupRoute(pageURL: string, network: PickupNetwork): PickupRoute {
  const page = frontendBase(pageURL.split(/[?#]/u, 1)[0]!)
  const base = page.replace(/\/p$/u, '')
  if (network.pairing_url && [network.link_host, network.backup_entry].some(entry =>
    entry && frontendBase(entry) === base,
  )) {
    return { kind: 'pinned', service: canonicalPairingEndpoint(network.pairing_url).baseURL }
  }
  const { origin, pathname: mount } = new URL(base)
  return { kind: 'discover', origin, mount, url: origin + '/.well-known/windshare' }
}

function field(value: unknown, name: string): unknown {
  if (!value || typeof value !== 'object' || !Object.hasOwn(value, name)) return undefined
  return (value as Record<string, unknown>)[name]
}

export function declaredService(route: Extract<PickupRoute, { kind: 'discover' }>, document: unknown): string {
  const path = field(field(document, 'pairing'), route.mount)
  if (typeof path !== 'string' || !path.startsWith('/') || path.endsWith('/')) {
    throw new TypeError('Missing pairing service')
  }
  // Reject aliases rather than silently selecting a different proxy route.
  const address = route.origin + path
  if (canonicalPairingEndpoint(address).baseURL !== address) throw new TypeError('Invalid pairing path')
  return address
}
