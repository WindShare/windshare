import {
  conservativeDeliveryMilliseconds, estimateCompletion, INITIAL_BLOCK_MILLISECONDS, repeatedResponseMilliseconds,
  type DeliveryEstimate, type DeliveryLoad, type DeliveryProgress,
} from './completion'

export const PROBE_INTERVAL_MILLISECONDS = 5000
export const MINIMUM_RESCUE_MILLISECONDS = 10
export const RESCUE_POLL_MILLISECONDS = 10
const HEDGE_DELAY_FACTOR = 2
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
}

export type RescueReason = 'faster-delivery' | 'no-progress' | 'bootstrap-overdue' | 'forecast-overdue'

// Protect a measured stream only until the alternative would merit rescue.
// Repeated replies may already demonstrate a shorter useful wait.
export function frontierBudgetMilliseconds(alternative: DeliveryLoad, bytes: number): number {
  const silence = HEDGE_DELAY_FACTOR * conservativeDeliveryMilliseconds(estimateCompletion(alternative, bytes))
  return Math.min(silence, repeatedResponseMilliseconds(alternative, bytes))
}

export function rescueDecision(
  progress: DeliveryProgress, initial: DeliveryEstimate, alternative: DeliveryEstimate,
): RescueReason | undefined {
  // Exhausting estimated payload bytes is not wire completion; terminal control
  // frames and sealed overhead can still be lost until the attempt completes.
  if (progress.completed || progress.elapsedMilliseconds < MINIMUM_RESCUE_MILLISECONDS) return undefined
  const alternativeMilliseconds = conservativeDeliveryMilliseconds(alternative)
  // Give an active request at least one alternative delivery interval before
  // spending duplicate work on a transient startup or scheduling burst.
  if (progress.elapsedMilliseconds < alternativeMilliseconds) return undefined
  if (alternative.evidence !== 'unknown') {
    // Latency can rescue an unanswered request, but cannot prove a faster
    // finish once the current lane has begun delivering fragments.
    if ((alternative.evidence === 'service' || alternative.evidence === 'stale-service' || progress.awaitingFirstReceipt) &&
        progress.remainingBytes > 0 && progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * alternativeMilliseconds) {
      return 'faster-delivery'
    }
    // Once the primary carrier is retired, its stale forecast cannot delay
    // recovery past the surviving lane's migration and hedge window.
    const silenceThreshold = progress.carrierRetired
      ? HEDGE_DELAY_FACTOR * alternativeMilliseconds
      : Math.max(initial.milliseconds, HEDGE_DELAY_FACTOR * alternativeMilliseconds)
    if (progress.silentMilliseconds >= silenceThreshold) {
      return 'no-progress'
    }
    // A trickle can miss its forecast indefinitely without going silent.
    // Only spend the frontier's one hedge after a measured slowdown has
    // already cost two delivery intervals and still has that much left.
    const interval = Math.max(INITIAL_BLOCK_MILLISECONDS, alternativeMilliseconds)
    if ((alternative.evidence === 'response' || alternative.evidence === 'stale-response') && progress.remaining.evidence === 'service' &&
        progress.remainingBytes > 0 && progress.elapsedMilliseconds >= HEDGE_DELAY_FACTOR * Math.max(initial.milliseconds, interval) &&
        progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * interval) return 'forecast-overdue'
    return undefined
  }
  // Unknown alternatives retain a bounded liveness escape, but cannot consume a
  // rescue merely by presenting an optimistic bootstrap score.
  const bootstrapBase = progress.carrierRetired
    ? alternative.milliseconds
    : Math.max(initial.milliseconds, alternative.milliseconds)
  return progress.silentMilliseconds >= HEDGE_DELAY_FACTOR * bootstrapBase
    ? 'bootstrap-overdue' : undefined
}
