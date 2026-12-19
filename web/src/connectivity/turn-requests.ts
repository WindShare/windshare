import type { TURNMode, TURNRecheck } from '../protocol/turn-control'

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

  begin(mode: TURNMode, now: number): FullRequest | undefined {
    const owner = this[mode]
    // Sender deadlines survive exhaustion of the control exchange retries.
    const recheckDue = now >= owner.recheck || now >= this.parallel.recheck
    if (!recheckDue && (owner.complete || now < owner.due)) return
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
