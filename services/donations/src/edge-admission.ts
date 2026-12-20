import { randomInt } from 'node:crypto'
import type { DonationsEnv } from './env'
import type { BurstRoute } from './admin/route'
import type { VerificationFailure } from './checkout/turnstile'
import type { LimitedBy } from './rate-limit'
import { emit } from './log'

export const BURST_SECONDS = 10
const SAMPLE_EVERY = 100
const REJECTION_BATCH = 100

export const CHECKOUT_BURST = { operation: 'create_crypto_intent', bucket: 'crypto_checkout' } as const
type EdgeRoute = BurstRoute | typeof CHECKOUT_BURST
type CheckoutFailure = VerificationFailure | 'misconfigured' | 'paused'
type RejectionKey = EdgeRoute['operation'] | CheckoutFailure | LimitedBy

// Only fixed operation names live in the isolate. Report sparse rejections
// immediately and carry partial batches to the next window without a timer.
const rejections = new Map<RejectionKey, { window: number; pending: number }>()

function rejectionCount(operation: RejectionKey, nowSec: number): number {
  const window = Math.floor(nowSec / BURST_SECONDS)
  const previous = rejections.get(operation)
  const rejected = (previous?.pending ?? 0) + 1
  if (previous?.window === window && rejected < REJECTION_BATCH) {
    previous.pending = rejected
    return 0
  }
  rejections.set(operation, { window, pending: 0 })
  return rejected
}

export function logCheckoutRejected(
  failure: CheckoutFailure | { code: 'rate_limited'; limitedBy: LimitedBy; retryAfterSeconds: number },
  nowSec: number,
): void {
  const reason = typeof failure === 'string' ? failure : failure.limitedBy
  const rejected = rejectionCount(reason, nowSec)
  if (rejected === 0) return
  const alert = reason === 'global' || reason === 'both' || reason === 'verification_unavailable' || reason === 'misconfigured'
  const context = typeof failure === 'string' ? { reason } : {
    reason: failure.code, limited_by: failure.limitedBy, retry_after_seconds: failure.retryAfterSeconds,
  }
  emit(alert ? 'warn' : 'info', 'donation.crypto_checkout_rejected', {
    operation: CHECKOUT_BURST.operation, rejected, ...context,
  })
}

function recordRejection({ operation, bucket }: EdgeRoute, nowSec: number): void {
  const rejected = rejectionCount(operation, nowSec)
  if (rejected === 0) return
  console.info(JSON.stringify({
    event: 'donation_edge_throttled', operation, bucket, rejected, retryAfterSeconds: BURST_SECONDS,
  }))
}

export function sampleEdge(
  route: BurstRoute | null,
  outcome: 'invalid_headers' | 'verify_session' | 'unknown_route',
): void {
  if (randomInt(SAMPLE_EVERY) === 0) {
    console.info(JSON.stringify({
      event: 'donation_edge_request', operation: route?.operation ?? 'unknown', bucket: route?.bucket,
      outcome, sampleRate: 1 / SAMPLE_EVERY,
    }))
  }
}

export async function withinBurst(
  env: DonationsEnv,
  source: string,
  route: EdgeRoute,
  nowSec: number,
): Promise<boolean> {
  const limiter = env.DONATION_BURSTS
  if (!limiter) return true
  const { operation, bucket } = route
  try {
    if ((await limiter.limit({ key: bucket + '/' + source })).success) return true
  } catch {
    // This local guard only sheds bursts. Authoritative checks still run downstream.
    console.warn(JSON.stringify({ event: 'donation_limit_unavailable', operation, bucket }))
    return true
  }
  recordRejection(route, nowSec)
  return false
}
