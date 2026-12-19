import { randomInt } from 'node:crypto'
import type { DonationsEnv } from './env'

export const BURST_SECONDS = 10
const SAMPLE_EVERY = 100
const REJECTION_BATCH = 100
type Operation = 'login' | 'logout' | 'admin'

// Only fixed operation names live in the isolate. Report sparse rejections
// immediately and carry partial batches to the next window without a timer.
const rejections = new Map<Operation, { window: number; pending: number }>()

function recordRejection(operation: Operation, nowSec: number): void {
  const window = Math.floor(nowSec / BURST_SECONDS)
  const previous = rejections.get(operation)
  const rejected = (previous?.pending ?? 0) + 1
  if (previous?.window === window && rejected < REJECTION_BATCH) {
    previous.pending = rejected
    return
  }
  rejections.set(operation, { window, pending: 0 })
  console.info(JSON.stringify({ event: 'donation_edge_throttled', operation, rejected, retryAfterSeconds: BURST_SECONDS }))
}

export function sampleEdge(operation: string, outcome: string): void {
  if (randomInt(SAMPLE_EVERY) === 0) {
    console.info(JSON.stringify({ event: 'donation_edge_request', operation, outcome, sampleRate: 1 / SAMPLE_EVERY }))
  }
}

export async function withinBurst(
  env: DonationsEnv,
  source: string,
  operation: Operation,
  nowSec: number,
): Promise<boolean> {
  const limiter = env.DONATION_BURSTS
  if (!limiter) return true
  try {
    if ((await limiter.limit({ key: operation + '/' + source })).success) return true
  } catch {
    // A local shedding failure must not disable sign-in. The authoritative
    // session checks and durable login attempt limits still run downstream.
    console.warn(JSON.stringify({ event: 'donation_limit_unavailable', operation }))
    return true
  }
  recordRejection(operation, nowSec)
  return false
}
