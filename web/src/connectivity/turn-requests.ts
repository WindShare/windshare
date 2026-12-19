import type { TURNMode, TURNRecheck } from '../protocol/turn-control'
import type { TURNNeed } from './turn-demand'

export interface Retry { failures: number; due: number }
export interface FullRequest extends Retry { mode: TURNMode; complete: boolean; recheck: number }

function deadline(now: number, delay: bigint): number {
  return delay === 0n ? Infinity : now + Number(delay)
}

function batch(mode: TURNMode): FullRequest {
  return { mode, complete: false, failures: 0, due: 0, recheck: Infinity }
}

export class TURNRequestPlan {
  readonly parallel = batch('parallel')
  readonly all = batch('all')

  // A sender deadline authorizes recovery even without a first grant. A
  // parallel deadline alone must never widen discovery to fallback services.
  next(need: TURNNeed, now: number): TURNMode | undefined {
    if (need.recovery === 'all' && now >= this.all.recheck) return 'all'
    if (need.recovery && now >= this.parallel.recheck) return need.discovery ?? 'parallel'
    if (!need.discovery) return
    const owner = this[need.discovery]
    if (!owner.complete && now >= owner.due) return need.discovery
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
