import type { DonationsEnv } from '../env'
import {
  MAX_ADMIN_BODY_BYTES,
  adminJsonResponse,
  hasMediaType,
  isSameOriginRequest,
  parseJsonObject,
  readBoundedText,
} from '../http'
import { constantTimeEqual } from '../verify'

export function verifyAdminMutationGuards(
  request: Request,
  env: DonationsEnv,
  expectedCsrf: string,
): Response | null {
  if (!isSameOriginRequest(request, new URL(request.url).origin, env.DONATE_PUBLIC_ORIGIN)) {
    return adminJsonResponse({ error: 'forbidden_origin' }, 403)
  }
  const csrfHeader = request.headers.get('X-CSRF-Token')
  if (csrfHeader === null || !constantTimeEqual(csrfHeader, expectedCsrf)) {
    return adminJsonResponse({ error: 'invalid_csrf_token' }, 403)
  }
  return null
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
