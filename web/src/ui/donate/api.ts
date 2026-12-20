import { withAbortSignals } from '../../contracts/cancellation'
import { DONATE_API_ORIGIN } from './config'
import { isValidEpochSeconds } from './format'
import type {
  CryptoIntentRequest,
  CryptoIntentResponse,
  PublicWallEntry,
  PublicWallResponse,
} from './types'

const WALL_TIMEOUT_MS = 6_000
const INTENT_TIMEOUT_MS = 10_000
// Siteverify runs before invoice creation. Its deadline is independent of human interaction.
const VERIFIED_INTENT_TIMEOUT_MS = 16_000
const CHECKOUT_CONFIG_TIMEOUT_MS = 5_000
const MAX_RETRY_AFTER_SECONDS = 60
const INVALID_RESPONSE_ERROR_CODE = 'invalid_response'
const RATE_LIMITED_STATUS = 429
const RATE_LIMITED_ERROR_CODE = 'rate_limited'
const INVALID_AMOUNT_ERROR_CODE = 'invalid_amount'
const CRYPTO_UNAVAILABLE_ERROR_CODES: ReadonlySet<string> = new Set([
  'crypto_checkout_paused',
  'crypto_not_configured',
])

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isNonEmptyString(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0
}

function isNullableString(value: unknown): value is string | null {
  return value === null || typeof value === 'string'
}

function isNonNegativeFiniteNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0
}

function isValidWallTimestamp(value: unknown): value is number {
  return typeof value === 'number' && isValidEpochSeconds(value)
}

function isValidCheckoutHttpsUrl(raw: unknown): raw is string {
  if (typeof raw !== 'string') return false
  try {
    const parsed = new URL(raw)
    // Require an absolute credential-free https: URL so malformed or compromised API
    // responses cannot execute javascript: on the E2EE receiver origin or navigate to /undefined.
    return (
      parsed.protocol === 'https:'
      && parsed.username === ''
      && parsed.password === ''
    )
  } catch {
    return false
  }
}

function parsePublicWallEntry(raw: unknown): PublicWallEntry | null {
  if (!isRecord(raw)) return null
  const {
    id,
    provider,
    displayName,
    amountMinor,
    currency,
    minorDigits,
    message,
    donatedAt,
  } = raw
  if (
    !isNonEmptyString(id)
    || !isNonEmptyString(provider)
    || !isNullableString(displayName)
    || !isNonNegativeFiniteNumber(amountMinor)
    || !isNonEmptyString(currency)
    || !isNonNegativeFiniteNumber(minorDigits)
    || !isNullableString(message)
    || !isValidWallTimestamp(donatedAt)
  ) {
    return null
  }
  return {
    id,
    provider,
    displayName,
    amountMinor,
    currency,
    minorDigits,
    message,
    donatedAt,
  }
}

function parsePublicWallEntryList(raw: unknown): PublicWallEntry[] | null {
  if (!Array.isArray(raw)) return null
  const parsed: PublicWallEntry[] = []
  for (const item of raw) {
    const entry = parsePublicWallEntry(item)
    if (entry === null) return null
    parsed.push(entry)
  }
  return parsed
}

export function parsePublicWallResponse(raw: unknown): PublicWallResponse | null {
  if (!isRecord(raw)) return null
  const { version, entries, topSupporters } = raw
  if (typeof version !== 'number' || !Number.isFinite(version)) return null

  const parsedEntries = parsePublicWallEntryList(entries)
  if (parsedEntries === null) return null

  // Treat an absent topSupporters field as empty during rolling deploys, while still
  // rejecting malformed values whenever the field is present.
  const parsedTopSupporters = topSupporters === undefined
    ? []
    : parsePublicWallEntryList(topSupporters)
  if (parsedTopSupporters === null) return null

  return {
    version,
    entries: parsedEntries,
    topSupporters: parsedTopSupporters,
  }
}

export function parseCryptoIntentResponse(raw: unknown): CryptoIntentResponse | null {
  if (!isRecord(raw)) return null
  const { intentId, invoiceUrl } = raw
  if (typeof intentId !== 'string' || intentId.trim().length === 0) return null
  if (!isValidCheckoutHttpsUrl(invoiceUrl)) return null
  return { intentId, invoiceUrl }
}

export interface WallFetchOptions {
  readonly cache?: RequestCache
  readonly signal?: AbortSignal
}

export class DonateApiError extends Error {
  readonly status: number
  readonly code: string | null
  readonly retryAfterSeconds: number | null

  constructor(status: number, code: string | null, retryAfterSeconds: number | null = null) {
    super(code ?? `Request failed with status ${status}`)
    this.name = 'DonateApiError'
    this.status = status
    this.code = code
    this.retryAfterSeconds = retryAfterSeconds
  }
}

export type CryptoIntentErrorKind =
  | 'unavailable'
  | 'rate_limited'
  | 'verification_failed'
  | 'invalid_amount'
  | 'failed'

export function classifyCryptoIntentError(error: unknown): CryptoIntentErrorKind {
  if (error instanceof DonateApiError) {
    // Match explicit unavailable codes instead of status 503 so transient edge/proxy
    // 503 responses still surface the retryable failure path.
    if (error.code !== null && CRYPTO_UNAVAILABLE_ERROR_CODES.has(error.code)) {
      return 'unavailable'
    }
    if (error.status === RATE_LIMITED_STATUS || error.code === RATE_LIMITED_ERROR_CODE) {
      return 'rate_limited'
    }
    if (error.code === 'verification_failed') return 'verification_failed'
    if (error.code === INVALID_AMOUNT_ERROR_CODE) {
      return 'invalid_amount'
    }
  }
  return 'failed'
}

function retryAfterSeconds(response: Response): number | null {
  if (response.status !== RATE_LIMITED_STATUS) return null
  const raw = response.headers.get('Retry-After')
  // This Worker sends delta-seconds only. An intermediary's malformed response
  // must not disable checkout indefinitely.
  if (!raw || !/^\d+$/.test(raw)) return null
  const seconds = Number(raw)
  return seconds > 0 && seconds <= MAX_RETRY_AFTER_SECONDS ? seconds : null
}

async function readErrorCode(response: Response): Promise<string | null> {
  try {
    const body: unknown = await response.json()
    return isRecord(body) && typeof body.error === 'string' ? body.error : null
  } catch {
    return null
  }
}

async function readJsonPayload(response: Response, requestSignal: AbortSignal): Promise<unknown> {
  try {
    return await response.json()
  } catch (error) {
    if (requestSignal.aborted) throw error
    throw new DonateApiError(response.status, INVALID_RESPONSE_ERROR_CODE)
  }
}

function requestPayload<T>(
  path: string,
  init: RequestInit,
  timeoutMs: number,
  signal: AbortSignal | undefined,
  parse: (body: unknown) => T | null,
): Promise<T> {
  // Keep the deadline and caller cancellation active through body consumption.
  return withAbortSignals([AbortSignal.timeout(timeoutMs), signal], async requestSignal => {
    const response = await fetch(`${DONATE_API_ORIGIN}${path}`, { ...init, signal: requestSignal })
    if (!response.ok) throw new DonateApiError(response.status, await readErrorCode(response), retryAfterSeconds(response))
    const parsed = parse(await readJsonPayload(response, requestSignal))
    if (parsed === null) throw new DonateApiError(response.status, INVALID_RESPONSE_ERROR_CODE)
    return parsed
  })
}

export function fetchDonationWall(
  options: WallFetchOptions = {},
): Promise<PublicWallResponse> {
  return requestPayload('/v1/donations/wall', {
    method: 'GET',
    ...(options.cache === undefined ? {} : { cache: options.cache }),
  }, WALL_TIMEOUT_MS, options.signal, parsePublicWallResponse)
}

export interface CheckoutChallenge {
  readonly siteKey: string
  readonly action: string
}

export function fetchCheckoutConfig(signal: AbortSignal) {
  return requestPayload('/v1/donations/crypto-checkout', {
    method: 'GET', cache: 'no-store',
  }, CHECKOUT_CONFIG_TIMEOUT_MS, signal, (raw): { turnstile: CheckoutChallenge | null } | null => {
    if (!isRecord(raw)) return null
    const widget = raw.turnstile
    if (widget === null) return { turnstile: null }
    if (!isRecord(widget) || !isNonEmptyString(widget.siteKey) || !isNonEmptyString(widget.action)) return null
    return { turnstile: { siteKey: widget.siteKey, action: widget.action } }
  })
}

export async function createCryptoIntent(
  payload: CryptoIntentRequest,
  signal?: AbortSignal,
): Promise<CryptoIntentResponse> {
  return requestPayload('/v1/donations/crypto-intents', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  }, payload.turnstileToken ? VERIFIED_INTENT_TIMEOUT_MS : INTENT_TIMEOUT_MS, signal, parseCryptoIntentResponse)
}
