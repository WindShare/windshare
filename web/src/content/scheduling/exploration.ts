import { conservativeDeliveryMilliseconds, INITIAL_BLOCK_MILLISECONDS, type DeliveryEstimate, type DeliveryProgress } from './completion'
import type { RescueTrace } from './observation'
import type { RescueCandidate } from './receive-window'
import type { ContentCapacity } from './selection'

export const PROBE_INTERVAL_MILLISECONDS = 5000
export const MINIMUM_RESCUE_MILLISECONDS = 10
export const RESCUE_POLL_MILLISECONDS = 10
export const HEDGE_DELAY_FACTOR = 2
export const MAXIMUM_SUPPLEMENTS = 2
export type DispatchPurpose = 'content' | 'probe' | 'sample' | 'rescue' | 'capacity-recovery'

export function isExploratoryDispatch(purpose: DispatchPurpose): boolean {
  return purpose === 'probe' || purpose === 'sample'
}

/** Rescue authority is independent of the budget for sampling unique queued work. */
export class LaneRescues {
  #active = 0
  get available(): boolean { return this.#active < MAXIMUM_SUPPLEMENTS }
  acquire(): boolean {
    if (this.#active >= MAXIMUM_SUPPLEMENTS) return false
    this.#active += 1
    return true
  }
  release(): void { this.#active -= 1 }

  // A pending intent must own neither a duplicate slot nor a consumer
  // reservation until both can be acquired in the same allocation pass.
  capacity(base: ContentCapacity | undefined, trace?: RescueTrace): ContentCapacity {
    return {
      lastServed: () => base?.lastServed() ?? 0,
      readiness: () => {
        if (!this.available) {
          if (trace) trace.firstBlocker ??= 'rescue-budget'
          return 'network'
        }
        const readiness = base?.readiness() ?? 'ready'
        if (trace && readiness !== 'ready') trace.firstBlocker ??= 'capacity'
        return readiness
      },
      acquire: () => {
        if (!this.acquire()) {
          if (trace) trace.firstBlocker ??= 'rescue-budget'
          return undefined
        }
        let release: (() => void) | undefined
        try { release = base?.acquire() } catch (error) { this.release(); throw error }
        if (base !== undefined && release === undefined) {
          if (trace) trace.firstBlocker ??= 'capacity'
          this.release()
          return undefined
        }
        return () => { try { release?.() } finally { this.release() } }
      },
    }
  }
}

export type RescueReason = 'faster-delivery' | 'no-progress' | 'bootstrap-overdue' | 'forecast-overdue'

export function forecastDeadline(initial: DeliveryEstimate): number {
  return HEDGE_DELAY_FACTOR * Math.max(initial.milliseconds, INITIAL_BLOCK_MILLISECONDS)
}

// Without a measurement only silence can justify a duplicate. A retired
// carrier can no longer realize its original queue forecast.
function bootstrapRescue(
  progress: DeliveryProgress, initial: DeliveryEstimate, alternative: DeliveryEstimate,
): RescueReason | undefined {
  const deadline = progress.carrierRetired ? alternative.milliseconds : Math.max(initial.milliseconds, alternative.milliseconds)
  return progress.silentMilliseconds >= HEDGE_DELAY_FACTOR * deadline ? 'bootstrap-overdue' : undefined
}

export function rescueDecision(
  progress: DeliveryProgress, initial: DeliveryEstimate, candidate: RescueCandidate,
): RescueReason | undefined {
  if (progress.completed || progress.elapsedMilliseconds < MINIMUM_RESCUE_MILLISECONDS) return
  const { reservation, forecast: alternative, unfinishedBytes } = candidate
  const measured = alternative.evidence === 'service' || alternative.evidence === 'stale-service'
  const overdue = progress.remainingBytes > 0 && progress.remaining.evidence === 'service' &&
    progress.elapsedMilliseconds >= forecastDeadline(initial)
  // An idle stream can act on a confirmed forecast miss immediately.
  // A busy one would trade useful parallel work for a duplicate.
  const canRecoverEarly = overdue && measured && unfinishedBytes === 0
  if (progress.elapsedMilliseconds < reservation.milliseconds && !canRecoverEarly) return
  if (alternative.evidence === 'unknown') return bootstrapRescue(progress, initial, alternative)

  const cost = conservativeDeliveryMilliseconds(alternative)
  // Require a full delivery interval in savings. Charge uncertainty
  // once against the forecast, not again against the savings margin.
  const faster = progress.remaining.milliseconds > cost + alternative.milliseconds
  // Earlier work draining on the same lane only defers latency-based races.
  // Even an exhausted payload can still be missing its terminal frame.
  if (progress.remainingBytes > 0 && (measured || progress.unansweredMilliseconds >= cost) && faster) return 'faster-delivery'
  // Uncertain reply spacing can veto a speculative race, but must not
  // postpone recovery from a silent primary beyond the reservation budget.
  const silence = Math.max(progress.carrierRetired ? 0 : initial.milliseconds,
    HEDGE_DELAY_FACTOR * conservativeDeliveryMilliseconds(reservation))
  if (progress.silentMilliseconds >= silence) return 'no-progress'

  // A missed bootstrap alone is normal on narrow links. Require measured
  // slow progress with most of the wait still ahead before a blind trial.
  if (!measured && overdue && progress.elapsedMilliseconds >= HEDGE_DELAY_FACTOR * cost &&
      progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * progress.elapsedMilliseconds) return 'forecast-overdue'
}
