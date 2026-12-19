import type { TURNGrant, TURNMode, TURNRecheck } from '../protocol/turn-control'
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

export interface Retry { failures: number; due: number }
export interface FullRequest extends Retry { mode: TURNMode; complete: boolean; recheck: number }

function deadline(now: number, delay: bigint): number {
  return delay === 0n ? Infinity : now + Number(delay)
}

function batch(mode: TURNMode): FullRequest {
  return { mode, complete: false, failures: 0, due: 0, recheck: Infinity }
}

function ready(batch: FullRequest, now: number): boolean {
  return !batch.complete && now >= batch.due
}

export class TURNRequestPlan {
  readonly parallel = batch('parallel')
  readonly all = batch('all')

  // Discovery can start a new batch. Recovery can only revisit a scheduled one.
  // A parallel deadline alone must not reissue abandoned fallback credentials.
  next(need: TURNNeed, now: number): TURNMode | undefined {
    if ((need.discovery === 'all' && ready(this.all, now)) ||
        (canRecover(need, 'fallback') && now >= this.all.recheck)) return 'all'
    if ((need.discovery && ready(this.parallel, now)) ||
        (canRecover(need, 'parallel') && now >= this.parallel.recheck)) return 'parallel'
  }

  begin(mode: TURNMode, now: number): FullRequest {
    const owner = this[mode]
    if (owner.complete) {
      owner.complete = false
      owner.failures = owner.due = 0
    }
    if (now >= owner.recheck) owner.recheck = Infinity
    if (mode === 'all') {
      // Escalation supersedes control retries but keeps parallel deadlines.
      this.parallel.complete = true
      if (now >= this.parallel.recheck) this.parallel.recheck = Infinity
    }
    return owner
  }

  observe(mode: TURNMode, now: number, windows: TURNRecheck): void {
    this.parallel.recheck = deadline(now, windows.parallelMs)
    // A parallel issuer may now require slow delivery before another probe.
    // Only an all response sees every outstanding fallback deadline.
    const fallback = deadline(now, windows.fallbackMs)
    this.all.recheck = mode === 'all' ? fallback : Math.min(this.all.recheck, fallback)
  }

  backfill(): void {
    this.parallel.complete = this.all.complete = false
  }
}
