import { randomInt } from 'node:crypto'
import type { BurstRoute } from './admin/route'

export const BURST_SECONDS = 10
const SAMPLE_EVERY = 100
const REJECTION_BATCH = 100

export const CHECKOUT_BURST = { operation: 'create_crypto_intent', bucket: 'crypto_checkout' } as const
type EdgeRoute = BurstRoute | typeof CHECKOUT_BURST

// Only fixed operation names live in the isolate. Report sparse rejections
// immediately and carry partial batches to the next window without a timer.
const rejections = new Map<EdgeRoute['operation'], { window: number; pending: number }>()

function recordRejection({ operation, bucket }: EdgeRoute, nowSec: number): void {
  const window = Math.floor(nowSec / BURST_SECONDS)
  const previous = rejections.get(operation)
  const rejected = (previous?.pending ?? 0) + 1
  if (previous?.window === window && rejected < REJECTION_BATCH) {
    previous.pending = rejected
    return
  }
  rejections.set(operation, { window, pending: 0 })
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
  limiter: RateLimit | undefined,
  source: string,
  route: EdgeRoute,
  nowSec: number,
): Promise<boolean> {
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
