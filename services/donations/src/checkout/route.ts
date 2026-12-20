import { BURST_SECONDS, CHECKOUT_BURST, logCheckoutRejected, withinBurst } from '../edge-admission'
import { parseAllowedOrigins, resolveCryptoCheckoutApiKey, type DonationsEnv, type RuntimeDeps } from '../env'
import {
  MAX_CRYPTO_INTENT_BODY_BYTES,
  getDonationWallStub,
  hasMediaType,
  jsonResponse,
  parseJsonObject,
  readBoundedText,
} from '../http'
import { emit, logCryptoIntentCreated, logCryptoInvoiceFailed, logRequestSourceRejected } from '../log'
import { MAX_DISPLAY_NAME_CODEPOINTS, MAX_MESSAGE_CODEPOINTS, type CryptoCheckoutIntent } from '../model'
import { createNowPaymentsInvoice, type FetchLike } from '../providers'
import { formatUsdMinorForInvoice, parseCryptoUsdAmount, parseOptionalBoundedText } from '../sanitize'
import { requestSource } from '../source'
import { CHECKOUT_ACTION, checkoutVerification, verifyCheckout, type CheckoutVerification } from './turnstile'

function cryptoCorsHeaders(origin: string): Record<string, string> {
  return {
    'Access-Control-Allow-Origin': origin,
    'Cache-Control': 'no-store',
    Vary: 'Origin',
  }
}

function rateLimited(cors: Record<string, string>, seconds: number): Response {
  return jsonResponse({ error: 'rate_limited' }, 429, {
    ...cors,
    'Retry-After': String(seconds),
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

  return { requestedUsdMinor, displayName: displayName.value, message: message.value, token: parsed.turnstileToken }
}

export async function handleCryptoCheckout(
  request: Request,
  env: DonationsEnv,
  deps: RuntimeDeps,
): Promise<Response> {
  const origin = request.headers.get('Origin')
  if (origin === null || !parseAllowedOrigins(env.ALLOWED_ORIGINS).has(origin)) {
    return jsonResponse({ error: 'forbidden_origin' }, 403, { 'Cache-Control': 'no-store' })
  }
  const cors = cryptoCorsHeaders(origin)
  if (request.method === 'OPTIONS') {
    return new Response(null, {
      status: 204,
      headers: {
        ...cors,
        'Access-Control-Allow-Methods': 'POST, OPTIONS',
        'Access-Control-Allow-Headers': 'Content-Type',
        'Access-Control-Max-Age': '600',
      },
    })
  }

  const apiKey = resolveCryptoCheckoutApiKey(env)
  const verification = checkoutVerification(env)
  if (apiKey === null || verification.kind === 'misconfigured') {
    logCheckoutRejected('misconfigured', deps.nowSec())
    return jsonResponse({ error: 'crypto_not_configured' }, 503, cors)
  }
  if (request.method === 'GET') {
    const turnstile = verification.kind === 'turnstile'
      ? { siteKey: verification.siteKey, action: CHECKOUT_ACTION }
      : null
    return jsonResponse({ turnstile }, 200, cors)
  }

  return createCheckout(request, env, deps, { origin, apiKey, verification })
}

async function createCheckout(
  request: Request,
  env: DonationsEnv,
  deps: RuntimeDeps,
  checkout: {
    origin: string
    apiKey: string
    verification: Exclude<CheckoutVerification, { kind: 'misconfigured' }>
  },
): Promise<Response> {
  const { origin, apiKey, verification } = checkout
  const cors = cryptoCorsHeaders(origin)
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
  if (!await withinBurst(env, source.key, CHECKOUT_BURST, deps.nowSec())) return rateLimited(cors, BURST_SECONDS)
  if (verification.kind === 'turnstile') {
    const failure = await verifyCheckout(verification.secret, form.token, origin, deps.fetchFn)
    if (failure !== null) {
      logCheckoutRejected(failure, deps.nowSec())
      return jsonResponse({ error: 'verification_failed' }, failure === 'verification_unavailable' ? 503 : 403, cors)
    }
  }

  // No client token or provider response crosses the Durable Object boundary.
  const created = await getDonationWallStub(env).createCryptoIntent({
    source: source.key,
    displayName: form.displayName,
    message: form.message,
    requestedUsdMinor: form.requestedUsdMinor,
    returnOrigin: origin,
    nowSec: deps.nowSec(),
  })
  if (created.ok) return issueInvoice(created.intent, apiKey, env, deps.fetchFn)
  if (created.code === 'crypto_checkout_paused') {
    logCheckoutRejected('paused', deps.nowSec())
    return jsonResponse({ error: created.code }, 503, cors)
  }
  logCheckoutRejected(created, deps.nowSec())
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

  emit('info', 'donation.crypto_invoice_created', { intent_id: intent.intentId })
  return jsonResponse({ intentId: intent.intentId, invoiceUrl: invoice.invoiceUrl }, 201, cors)
}
