import type { DonationsEnv } from '../env'
import { getDonationWallStub, hasMediaType, jsonResponse, parseJsonObject, readBoundedText } from '../http'
import { IDEMPOTENCY_KEY_HEADER, parseOptionalIdempotencyKey } from '../idempotency'
import { emit } from '../log'
import { requestSource } from '../source'
import { canonicalCode, hashCode, hashSource } from './code'

const MAX_REDEEM_BYTES = 1024
const NO_STORE = { 'Cache-Control': 'no-store' }

export async function handleRedeem(
  request: Request,
  env: DonationsEnv,
  nowSec: () => number,
): Promise<Response> {
  const source = requestSource(request, env.TRUSTED_PROXY_IPS)
  if (!source.ok) return jsonResponse({ error: source.error }, source.status, NO_STORE)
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
  const key = parseOptionalIdempotencyKey(request.headers.get(IDEMPOTENCY_KEY_HEADER))
  if (!key.ok) return jsonResponse({ error: 'invalid_idempotency_key' }, 400, NO_STORE)
  try {
    const result = await getDonationWallStub(env).redeemCode({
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
  } catch {
    emit('error', 'supershare_storage_unavailable', { source_bucket: sourceBucket })
    return jsonResponse({ error: 'service_unavailable' }, 503, NO_STORE)
  }
}
