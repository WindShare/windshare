import type { DonationsEnv } from '../env'
import {
  ADMIN_COOKIE_NAME,
  MAX_ADMIN_BODY_BYTES,
  adminJsonResponse,
  hasMediaType,
  isSameOriginRequest,
  parseCookie,
  parseJsonObject,
  readBoundedText,
} from '../http'

// Both session and anti-CSRF tokens encode 32 random bytes without padding.
const TOKEN = /^[A-Za-z0-9_-]{43}$/

export function verifyAdminOriginGuard(
  request: Request,
  expectedOrigin: string,
  env: DonationsEnv,
): Response | null {
  if (!isSameOriginRequest(request, expectedOrigin, env.DONATE_PUBLIC_ORIGIN)) {
    return adminJsonResponse({ error: 'forbidden_origin' }, 403)
  }
  return null
}

export function adminCredentials(
  request: Request,
  env: DonationsEnv,
): { token: string; csrf: string | null } | Response {
  const token = parseCookie(request.headers.get('Cookie'), ADMIN_COOKIE_NAME)
  if (token === null || !TOKEN.test(token)) return adminJsonResponse({ error: 'unauthorized' }, 401)
  if (request.method === 'GET') return { token, csrf: null }

  const originError = verifyAdminOriginGuard(request, new URL(request.url).origin, env)
  if (originError !== null) return originError
  const csrf = request.headers.get('X-CSRF-Token')
  if (csrf === null || !TOKEN.test(csrf)) return adminJsonResponse({ error: 'invalid_csrf_token' }, 403)
  return { token, csrf }
}

export async function readAdminJsonBody(
  request: Request,
): Promise<
  | { readonly ok: true; readonly data: Record<string, unknown> }
  | { readonly ok: false; readonly response: Response }
> {
  if (!hasMediaType(request, 'application/json')) {
    return { ok: false, response: adminJsonResponse({ error: 'unsupported_media_type' }, 400) }
  }
  const read = await readBoundedText(request, MAX_ADMIN_BODY_BYTES)
  if (!read.ok) {
    return { ok: false, response: adminJsonResponse({ error: 'body_too_large' }, 413) }
  }
  const data = parseJsonObject(read.text)
  if (data === null) {
    return { ok: false, response: adminJsonResponse({ error: 'invalid_json' }, 400) }
  }
  return { ok: true, data }
}
