import type { TURNGrant, TURNGrants, TURNMode } from '../protocol/turn-control'
import { canRecover, type TURNNeed } from './turn-demand'

const MAX_RENEWAL_DELAY_MS = 86_400_000n - 30_000n

// Waiting for useful work must not restart either clock on a dynamic grant.
export class ReceivedTURNGrant {
  readonly #grant: TURNGrant
  readonly #received: number

  constructor(grant: TURNGrant, received: number) {
    this.#grant = grant
    this.#received = received
  }

  at(now: number): TURNGrant | undefined {
    const grant = this.#grant
    if (!grant.validForMs) return grant
    const elapsed = BigInt(Math.max(0, Math.ceil(now - this.#received)))
    const renew = grant.renewAfterMs > MAX_RENEWAL_DELAY_MS ? MAX_RENEWAL_DELAY_MS : grant.renewAfterMs
    if (elapsed >= renew) return
    return { ...grant, validForMs: grant.validForMs - elapsed, renewAfterMs: renew - elapsed }
  }
}

const BACKOFF_MS = [2000, 10_000, 30_000] as const

export interface Retry { failures: number; due: number }
export interface FullRequest { mode: TURNMode; complete: boolean; discovery: Retry; recheck: Retry }

export function backoff(retry: Retry, now: number): void {
  retry.due = now + (BACKOFF_MS[retry.failures++] ?? Infinity)
}

function recheck(now: number, delay: bigint): Retry {
  return { failures: 0, due: delay === 0n ? Infinity : now + Number(delay) }
}

function batch(mode: TURNMode): FullRequest {
  return { mode, complete: false, discovery: { failures: 0, due: 0 }, recheck: { failures: 0, due: Infinity } }
}

function ready(batch: FullRequest, now: number): boolean {
  return !batch.complete && now >= batch.discovery.due
}

export class TURNRequestPlan {
  readonly parallel = batch('parallel')
  readonly all = batch('all')

  // Discovery can start a new batch. Recovery can only revisit a scheduled one.
  // A parallel deadline alone must not reissue abandoned fallback credentials.
  next(need: TURNNeed, now: number): TURNMode | undefined {
    if ((need.discovery === 'all' && ready(this.all, now)) ||
        (canRecover(need, 'fallback') && now >= this.all.recheck.due)) return 'all'
    if ((need.discovery && ready(this.parallel, now)) ||
        (canRecover(need, 'parallel') && now >= this.parallel.recheck.due)) return 'parallel'
  }

  begin(mode: TURNMode): FullRequest {
    const owner = this[mode]
    if (owner.complete) {
      owner.complete = false
      owner.discovery = { failures: 0, due: 0 }
    }
    if (mode === 'all') this.parallel.complete = true
    return owner
  }

  // Only a reply replaces the sender's schedule. An unanswered request backs
  // off the deadlines it covered, never one that opened while it was in flight.
  missed(mode: TURNMode, sent: number, now: number): void {
    backoff(this[mode].discovery, now)
    if (sent >= this.parallel.recheck.due) backoff(this.parallel.recheck, now)
    if (mode === 'all' && sent >= this.all.recheck.due) backoff(this.all.recheck, now)
  }

  observe(mode: TURNMode, now: number, reply: TURNGrants): void {
    const owner = this[mode]
    if (reply.status === 'retry_later' || reply.status === 'partial_retryable') backoff(owner.discovery, now)
    else owner.complete = true

    this.parallel.recheck = recheck(now, reply.recheck.parallelMs)
    // A parallel issuer may now require slow delivery before another probe.
    // Only an all response sees every outstanding fallback deadline.
    const fallback = recheck(now, reply.recheck.fallbackMs)
    if (mode === 'all' || fallback.due < this.all.recheck.due) this.all.recheck = fallback
  }

  backfill(): void {
    this.parallel.complete = this.all.complete = false
  }
}
