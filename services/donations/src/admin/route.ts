import { superShareRoute, type SuperShareRoute } from '../supershare/admin-routes'

// Donation IDs are 12 random bytes encoded as unpadded base64url.
const VISIBILITY_PATH = /^\/v1\/admin\/donations\/([A-Za-z0-9_-]{16})\/visibility$/

export type Mutation =
  | { kind: 'settings' | 'logout' | 'manual' | 'sync' }
  | { kind: 'visibility'; donationId: string }

type AdminRoute =
  | { kind: 'login' } | { kind: 'session' } | { kind: 'donations' }
  | { kind: 'supershare'; action: SuperShareRoute }
  | { kind: 'mutation'; action: Mutation }

export function resolveAdminRoute(method: string, path: string): AdminRoute | null {
  const action = superShareRoute(method, path)
  if (action) return { kind: 'supershare', action }
  switch (method + ' ' + path) {
    case 'POST /v1/admin/login': return { kind: 'login' }
    case 'GET /v1/admin/session': return { kind: 'session' }
    case 'GET /v1/admin/donations': return { kind: 'donations' }
    case 'PATCH /v1/admin/donations/config': return { kind: 'mutation', action: { kind: 'settings' } }
    case 'POST /v1/admin/logout': return { kind: 'mutation', action: { kind: 'logout' } }
    case 'POST /v1/admin/donations': return { kind: 'mutation', action: { kind: 'manual' } }
    case 'POST /v1/admin/donations/sync-afdian': return { kind: 'mutation', action: { kind: 'sync' } }
  }
  if (method !== 'POST') return null
  const donationId = VISIBILITY_PATH.exec(path)?.[1]
  return donationId ? { kind: 'mutation', action: { kind: 'visibility', donationId } } : null
}
