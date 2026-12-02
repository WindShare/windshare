import type { DonationsEnv } from '../env'
import { getSuperShareCodesStub, hasMediaType, jsonResponse, parseJsonObject, readBoundedText } from '../http'
import { IDEMPOTENCY_KEY_HEADER } from '../idempotency'
import { emit, logRequestSourceRejected, summarizeStorageError } from '../log'
import { requestSource } from '../source'
import { canonicalCode, hashCode, hashSource } from './code'

const MAX_REDEEM_BYTES = 1024
const NO_STORE = { 'Cache-Control': 'no-store' }
// Public redemption uses Idempotency-Key as an unauthenticated replay token, so match the
// desktop client's 16-byte hex nonce format instead of accepting short guessable strings.
const REDEEM_IDEMPOTENCY_KEY_PATTERN = /^[0-9a-f]{32}$/i

function parseOptionalRedeemIdempotencyKey(
  raw: string | null,
): { readonly ok: true; readonly value: string | null } | { readonly ok: false } {
  if (raw === null) return { ok: true, value: null }
  const trimmed = raw.trim()
  if (!REDEEM_IDEMPOTENCY_KEY_PATTERN.test(trimmed)) return { ok: false }
  return { ok: true, value: trimmed.toLowerCase() }
}

export async function handleRedeem(
  request: Request,
  env: DonationsEnv,
  nowSec: () => number,
): Promise<Response> {
  const source = requestSource(request, env.TRUSTED_PROXY_IPS)
  if (!source.ok) {
    logRequestSourceRejected({
      route: '/v1/supershare/redeem',
      reason: source.reason,
      status: source.status,
    })
    return jsonResponse({ error: source.error }, source.status, NO_STORE)
  }
  if (!hasMediaType(request, 'application/json'))
    return jsonResponse({ error: 'unsupported_media_type' }, 400, NO_STORE)
  const body = await readBoundedText(request, MAX_REDEEM_BYTES)
  if (!body.ok) return jsonResponse({ error: 'body_too_large' }, 413, NO_STORE)
  const data = parseJsonObject(body.text)
  const sourceBucket = hashSource(source.key)
  const code = canonicalCode(data?.code)
  if (!data || !code || Object.keys(data).length !== 1) {
    emit('warn', 'supershare_code_rejected', { reason: 'format', source_bucket: sourceBucket })
    return jsonResponse({ error: 'supershare_code_invalid' }, 400, NO_STORE)
  }
  const key = parseOptionalRedeemIdempotencyKey(request.headers.get(IDEMPOTENCY_KEY_HEADER))
  if (!key.ok) {
    emit('warn', 'supershare_code_rejected', { reason: 'invalid_idempotency_key', source_bucket: sourceBucket })
    return jsonResponse({ error: 'invalid_idempotency_key' }, 400, NO_STORE)
  }
  try {
    const result = await getSuperShareCodesStub(env).redeemCode({
      sourceBucket,
      codeHash: hashCode(code),
      idempotencyKey: key.value,
      now: nowSec(),
    })
    switch (result.status) {
      case 'invalid':
        return jsonResponse({ error: 'supershare_code_invalid' }, 400, NO_STORE)
      case 'rate_limited':
        return jsonResponse({ error: 'rate_limited' }, 429, {
          ...NO_STORE,
          'Retry-After': String(result.retryAfterSeconds),
        })
      case 'redeemed':
        return jsonResponse({ plan: result.plan }, 200, NO_STORE)
    }
  } catch (error) {
    emit('error', 'supershare_storage_unavailable', {
      source_bucket: sourceBucket,
      ...summarizeStorageError(error),
    })
    return jsonResponse({ error: 'service_unavailable' }, 503, NO_STORE)
  }
}
