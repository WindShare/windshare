import { superShareRoute, type SuperShareRoute } from '../supershare/admin-routes'

// Donation IDs are 12 random bytes encoded as unpadded base64url.
const VISIBILITY_PATH = /^\/v1\/admin\/donations\/([A-Za-z0-9_-]{16})\/visibility$/

export type Mutation =
  | { kind: 'settings' | 'manual' | 'sync' }
  | { kind: 'visibility'; donationId: string }

type SessionRoute =
  | { kind: 'logout' } | { kind: 'session' } | { kind: 'donations' }
  | { kind: 'supershare'; action: SuperShareRoute }
  | { kind: 'mutation'; action: Mutation }

const mutationOperations = {
  settings: 'update_settings', manual: 'create_donation', sync: 'sync_afdian', visibility: 'set_donation_visibility',
} as const satisfies Record<Mutation['kind'], string>

const superShareOperations = {
  batches: 'list_supershare_batches', codes: 'list_supershare_codes',
  create: 'create_supershare_codes', revoke: 'revoke_supershare_codes',
} as const satisfies Record<SuperShareRoute['kind'], string>

export const LOGIN_BURST = { operation: 'admin_login', bucket: 'login' } as const

export function sessionBurst(route: SessionRoute) {
  // A busy dashboard must never spend the budget needed to end a session.
  switch (route.kind) {
    case 'logout': return { operation: 'admin_logout', bucket: 'logout' } as const
    case 'session': return { operation: 'admin_session', bucket: 'admin' } as const
    case 'donations': return { operation: 'list_donations', bucket: 'admin' } as const
    case 'mutation': return { operation: mutationOperations[route.action.kind], bucket: 'admin' } as const
    case 'supershare': return { operation: superShareOperations[route.action.kind], bucket: 'admin' } as const
  }
}

export type SessionBurst = ReturnType<typeof sessionBurst>
export type BurstRoute = typeof LOGIN_BURST | SessionBurst

export function resolveAdminRoute(method: string, path: string): { kind: 'login' } | SessionRoute | null {
  const action = superShareRoute(method, path)
  if (action) return { kind: 'supershare', action }
  switch (method + ' ' + path) {
    case 'POST /v1/admin/login': return { kind: 'login' }
    case 'GET /v1/admin/session': return { kind: 'session' }
    case 'GET /v1/admin/donations': return { kind: 'donations' }
    case 'PATCH /v1/admin/donations/config': return { kind: 'mutation', action: { kind: 'settings' } }
    case 'POST /v1/admin/logout': return { kind: 'logout' }
    case 'POST /v1/admin/donations': return { kind: 'mutation', action: { kind: 'manual' } }
    case 'POST /v1/admin/donations/sync-afdian': return { kind: 'mutation', action: { kind: 'sync' } }
  }
  if (method !== 'POST') return null
  const donationId = VISIBILITY_PATH.exec(path)?.[1]
  return donationId ? { kind: 'mutation', action: { kind: 'visibility', donationId } } : null
}
