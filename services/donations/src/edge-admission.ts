import { randomInt } from 'node:crypto'
import type { DonationsEnv } from './env'
import type { BurstRoute } from './admin/route'

export const BURST_SECONDS = 10
const SAMPLE_EVERY = 100
const REJECTION_BATCH = 100

// Only fixed operation names live in the isolate. Report sparse rejections
// immediately and carry partial batches to the next window without a timer.
const rejections = new Map<BurstRoute['operation'], { window: number; pending: number }>()

function recordRejection({ operation, bucket }: BurstRoute, nowSec: number): void {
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
  env: DonationsEnv,
  source: string,
  route: BurstRoute,
  nowSec: number,
): Promise<boolean> {
  const limiter = env.DONATION_BURSTS
  if (!limiter) return true
  const { operation, bucket } = route
  try {
    if ((await limiter.limit({ key: bucket + '/' + source })).success) return true
  } catch {
    // A local shedding failure must not disable sign-in. The authoritative
    // session checks and durable login attempt limits still run downstream.
    console.warn(JSON.stringify({ event: 'donation_limit_unavailable', operation, bucket }))
    return true
  }
  recordRejection(route, nowSec)
  return false
}
