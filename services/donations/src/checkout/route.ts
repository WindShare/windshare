import { BURST_SECONDS, CHECKOUT_BURST, withinBurst } from '../edge-admission'
import {
  parseAllowedOrigins,
  resolveCryptoCheckoutApiKey,
  type DonationsEnv,
  type FetchLike,
  type RuntimeDeps,
} from '../env'
import {
  MAX_CRYPTO_INTENT_BODY_BYTES,
  getDonationWallStub,
  hasMediaType,
  jsonResponse,
  parseJsonObject,
  readBoundedText,
} from '../http'
import {
  logCryptoCheckoutRejected,
  logCryptoIntentCreated,
  logCryptoInvoiceCreated,
  logCryptoInvoiceFailed,
  logCryptoStorageError,
  logRequestSourceRejected,
  summarizeStorageError,
} from '../log'
import { MAX_DISPLAY_NAME_CODEPOINTS, MAX_MESSAGE_CODEPOINTS, type CryptoCheckoutIntent } from '../model'
import { createNowPaymentsInvoice } from '../providers'
import { formatUsdMinorForInvoice, parseCryptoUsdAmount, parseOptionalBoundedText } from '../sanitize'
import { requestSource } from '../source'
import type { CreateIntentResult } from '../wall-store'

const PREFLIGHT_MAX_AGE_SECONDS = '600'

function cryptoCorsHeaders(origin: string): Record<string, string> {
  return {
    'Access-Control-Allow-Origin': origin,
    'Cache-Control': 'no-store',
    Vary: 'Origin',
  }
}

function resolveAllowedOrigin(request: Request, env: DonationsEnv): string | null {
  const origin = request.headers.get('Origin')
  if (origin === null || !parseAllowedOrigins(env.ALLOWED_ORIGINS).has(origin)) {
    return null
  }
  return origin
}

function rateLimited(cors: Record<string, string>, seconds: number): Response {
  return jsonResponse({ error: 'rate_limited' }, 429, {
    ...cors,
    'Retry-After': String(seconds),
    // Retry-After is not CORS-safelisted; expose it explicitly so cross-origin clients can honor it.
    'Access-Control-Expose-Headers': 'Retry-After',
  })
}

function cryptoAmount(value: unknown): number | null {
  return typeof value === 'string' || typeof value === 'number' ? parseCryptoUsdAmount(value) : null
}

async function readCheckout(request: Request, cors: Record<string, string>) {
  if (!hasMediaType(request, 'application/json')) {
    return jsonResponse({ error: 'unsupported_media_type' }, 400, cors)
  }

  const bodyRead = await readBoundedText(request, MAX_CRYPTO_INTENT_BODY_BYTES)
  if (!bodyRead.ok) {
    return jsonResponse({ error: 'body_too_large' }, 413, cors)
  }
  const parsed = parseJsonObject(bodyRead.text)
  if (parsed === null) {
    return jsonResponse({ error: 'invalid_json' }, 400, cors)
  }

  const requestedUsdMinor = cryptoAmount(parsed.amountUsd)
  if (requestedUsdMinor === null) {
    return jsonResponse({ error: 'invalid_amount' }, 400, cors)
  }

  // Before checkout the donor can still correct the text. Never persist a clipped
  // contact that would lose its review signal by the time payment is confirmed.
  const displayName = parseOptionalBoundedText(parsed.displayName, MAX_DISPLAY_NAME_CODEPOINTS)
  const message = parseOptionalBoundedText(parsed.message, MAX_MESSAGE_CODEPOINTS)
  if (!displayName.ok || !message.ok) {
    return jsonResponse({ error: 'invalid_wall_text' }, 400, cors)
  }

  return { requestedUsdMinor, displayName: displayName.value, message: message.value }
}

export function handleCryptoIntentPreflight(request: Request, env: DonationsEnv): Response {
  const origin = resolveAllowedOrigin(request, env)
  if (origin === null) {
    return jsonResponse({ error: 'forbidden_origin' }, 403, { 'Cache-Control': 'no-store' })
  }
  return new Response(null, {
    status: 204,
    headers: {
      ...cryptoCorsHeaders(origin),
      'Access-Control-Allow-Methods': 'POST, OPTIONS',
      'Access-Control-Allow-Headers': 'Content-Type',
      'Access-Control-Max-Age': PREFLIGHT_MAX_AGE_SECONDS,
    },
  })
}

export async function handleCreateCryptoIntent(
  request: Request,
  env: DonationsEnv,
  deps: RuntimeDeps,
): Promise<Response> {
  const origin = resolveAllowedOrigin(request, env)
  if (origin === null) {
    return jsonResponse({ error: 'forbidden_origin' }, 403, { 'Cache-Control': 'no-store' })
  }
  const cors = cryptoCorsHeaders(origin)

  const apiKey = resolveCryptoCheckoutApiKey(env)
  if (apiKey === null) {
    return jsonResponse({ error: 'crypto_not_configured' }, 503, cors)
  }

  const form = await readCheckout(request, cors)
  if (form instanceof Response) return form

  const source = requestSource(request, env.TRUSTED_PROXY_IPS)
  if (!source.ok) {
    logRequestSourceRejected({
      route: '/v1/donations/crypto-intents',
      reason: source.reason,
      status: source.status,
    })
    return jsonResponse({ error: source.error }, source.status, cors)
  }

  const nowSec = deps.nowSec()
  if (!await withinBurst(env.CHECKOUT_BURSTS, source.key, CHECKOUT_BURST, nowSec)) {
    return rateLimited(cors, BURST_SECONDS)
  }

  let created: CreateIntentResult
  try {
    created = await getDonationWallStub(env).createCryptoIntent({
      source: source.key,
      displayName: form.displayName,
      message: form.message,
      requestedUsdMinor: form.requestedUsdMinor,
      returnOrigin: origin,
      nowSec,
    })
  } catch (error) {
    // Fail closed with CORS headers so cross-origin donors receive a retryable 503
    // instead of an opaque CORS-less 500 when the DonationWall DO rejects RPC.
    logCryptoStorageError(summarizeStorageError(error))
    return jsonResponse({ error: 'service_unavailable' }, 503, cors)
  }
  if (created.ok) return issueInvoice(created.intent, apiKey, env, deps.fetchFn)

  if (created.code === 'crypto_checkout_paused') {
    logCryptoCheckoutRejected({ reason: 'crypto_checkout_paused' })
    return jsonResponse({ error: created.code }, 503, cors)
  }
  logCryptoCheckoutRejected({
    reason: 'rate_limited',
    limitedBy: created.limitedBy,
    retryAfterSeconds: created.retryAfterSeconds,
  })
  return rateLimited(cors, created.retryAfterSeconds)
}

async function issueInvoice(
  intent: CryptoCheckoutIntent,
  apiKey: string,
  env: DonationsEnv,
  fetchFn: FetchLike,
): Promise<Response> {
  const origin = intent.returnOrigin
  const cors = cryptoCorsHeaders(origin)
  logCryptoIntentCreated({
    intentId: intent.intentId,
    requestedUsdMinor: intent.requestedUsdMinor,
    hasMessage: intent.message !== null,
  })

  const apiOrigin = new URL(env.DONATE_API_ORIGIN).origin
  const invoice = await createNowPaymentsInvoice({
    apiKey,
    priceAmountUsd: Number(formatUsdMinorForInvoice(intent.requestedUsdMinor)),
    orderId: intent.intentId,
    ipnCallbackUrl: `${apiOrigin}/v1/donations/webhooks/nowpayments`,
    successUrl: `${origin}/donate?status=submitted&intent=${encodeURIComponent(intent.intentId)}`,
    cancelUrl: `${origin}/donate`,
    fetchFn,
  })
  if (!invoice.ok) {
    logCryptoInvoiceFailed({
      intentId: intent.intentId,
      reason: invoice.reason,
    })
    return jsonResponse({ error: 'upstream_checkout_failed' }, 502, cors)
  }

  logCryptoInvoiceCreated({ intentId: intent.intentId })
  return jsonResponse({ intentId: intent.intentId, invoiceUrl: invoice.invoiceUrl }, 201, cors)
}
