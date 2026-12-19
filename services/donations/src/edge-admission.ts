import { randomInt } from 'node:crypto'
import type { DonationsEnv } from './env'

export const BURST_SECONDS = 10
const SAMPLE_EVERY = 100

export function sampleEdge(operation: string, outcome: string): void {
  if (randomInt(SAMPLE_EVERY) === 0) {
    console.info(JSON.stringify({ event: 'donation_edge_request', operation, outcome, sampleRate: 1 / SAMPLE_EVERY }))
  }
}

export async function withinBurst(
  env: DonationsEnv,
  source: string,
  operation: 'login' | 'admin',
): Promise<boolean> {
  const limiter = env.DONATION_BURSTS
  if (!limiter) return true
  try {
    const { success } = await limiter.limit({ key: operation + '/' + source })
    if (!success) sampleEdge(operation, 'rate_limited')
    return success
  } catch {
    // A local shedding failure must not disable sign-in. The authoritative
    // session checks and durable login attempt limits still run downstream.
    console.warn(JSON.stringify({ event: 'donation_limit_unavailable', operation }))
    return true
  }
}
