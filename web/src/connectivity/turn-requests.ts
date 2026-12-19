import type { TURNMode, TURNRecheck } from '../protocol/turn-control'

export interface Retry { failures: number; due: number }
export interface FullRequest extends Retry { mode: TURNMode; complete: boolean; recheck: number }
export interface ServiceCooldown { mode: TURNMode; until: number }

function deadline(now: number, delay: bigint): number {
  return delay === 0n ? Infinity : now + Number(delay)
}

// A targeted demand selects exactly one role.
export function serviceCooldown(now: number, windows: TURNRecheck): ServiceCooldown | undefined {
  if (windows.parallelMs) return { mode: 'parallel', until: deadline(now, windows.parallelMs) }
  if (windows.fallbackMs) return { mode: 'all', until: deadline(now, windows.fallbackMs) }
}

function batch(mode: TURNMode): FullRequest {
  return { mode, complete: false, failures: 0, due: 0, recheck: Infinity }
}

export class TURNRequestPlan {
  readonly parallel = batch('parallel')
  readonly all = batch('all')

  begin(mode: TURNMode, now: number): FullRequest | undefined {
    const owner = this[mode]
    // Allow one quota check without refilling the budget of a failing sibling.
    const quotaDue = now >= owner.recheck || now >= this.parallel.recheck
    if (!quotaDue && (owner.complete || now < owner.due)) return
    if (owner.complete) {
      owner.complete = false
      owner.failures = owner.due = 0
    }
    if (now >= owner.recheck) owner.recheck = Infinity
    if (mode === 'all') {
      // Escalation supersedes transient parallel retries, not quota wakeups.
      this.parallel.complete = true
      if (now >= this.parallel.recheck) this.parallel.recheck = Infinity
    }
    return owner
  }

  observe(mode: TURNMode, now: number, windows: TURNRecheck): void {
    this.parallel.recheck = deadline(now, windows.parallelMs)
    if (mode === 'all') this.all.recheck = deadline(now, windows.fallbackMs)
  }

  vacant(cooldown: ServiceCooldown): void {
    const owner = this[cooldown.mode]
    owner.recheck = Math.min(owner.recheck, cooldown.until)
    this.parallel.complete = this.all.complete = false
  }
}
