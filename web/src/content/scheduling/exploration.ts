import {
  conservativeDeliveryMilliseconds, estimateCompletion, estimateForRanking, estimateQueueMilliseconds,
  finishAfter, INITIAL_BLOCK_MILLISECONDS, MINIMUM_SAMPLE_MILLISECONDS,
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

// A single interval can include scheduling jitter. Give the trial lane 50%
// rate headroom when comparing it with a measured stream.
const TRIAL_RATE_HEADROOM = 1.5

// Neither projection grants credit or changes the rescue forecast.
export function frontierCosts(stream: DeliveryLoad, alternative: DeliveryLoad, bytes: number) {
  const { sample } = alternative
  if (!('replyMillisecondsPerByte' in sample) || !sample.replyMillisecondsPerByte) {
    // Without a timed comparison, protect only work that can start without
    // extra queueing. Receive credit alone permits a backlog.
    if (stream.sample.kind !== 'service' || estimateQueueMilliseconds(stream) > stream.sample.firstReceiptMilliseconds) return
    // A coalesced pair shows concurrent delivery, but cannot time it.
    // Allow a trial by the no-progress deadline without inferring a rate.
    const estimate = 'overlap' in sample && sample.overlap ? estimateCompletion : estimateForRanking
    return { current: estimateCompletion(stream, bytes).milliseconds,
      trial: HEDGE_DELAY_FACTOR * conservativeDeliveryMilliseconds(estimate(alternative, bytes)) }
  }
  let current: number
  let pace = sample.replyMillisecondsPerByte
  if (stream.sample.kind === 'service') {
    current = estimateCompletion(stream, bytes).milliseconds
    pace /= TRIAL_RATE_HEADROOM
  } else {
    if (stream.sample.kind !== 'response' || !stream.prefixMillisecondsPerByte) return
    // Repeating the initial wait for every fragment is already pessimistic.
    current = finishAfter(estimateQueueMilliseconds(stream), {
      startupMilliseconds: 0, workMilliseconds: bytes * stream.prefixMillisecondsPerByte,
    })
  }
  // A cold reservation alone can hide an entire block on a busy trial lane.
  const queue = Math.max(estimateQueueMilliseconds(alternative), pace * alternative.remainingBytes)
  const trial = finishAfter(queue, {
    startupMilliseconds: sample.firstReceiptMilliseconds,
    workMilliseconds: Math.max(MINIMUM_SAMPLE_MILLISECONDS, pace * bytes),
  })
  return { current, trial: conservativeDeliveryMilliseconds({ evidence: sample.kind, milliseconds: trial }) }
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
    // A pipeline still draining earlier work is not an unanswered lane.
    // The block's own silence deadline below remains independent of that traffic.
    if ((alternative.evidence === 'service' || alternative.evidence === 'stale-service' || progress.unansweredMilliseconds >= alternativeMilliseconds) &&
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
    // Missing the bootstrap estimate is normal on narrow links. Only try
    // an unmeasured duplicate while most of the wait is still ahead.
    const interval = Math.max(INITIAL_BLOCK_MILLISECONDS, alternativeMilliseconds)
    if ((alternative.evidence === 'response' || alternative.evidence === 'stale-response') && progress.remaining.evidence === 'service' &&
        progress.remainingBytes > 0 && progress.elapsedMilliseconds >= HEDGE_DELAY_FACTOR * Math.max(initial.milliseconds, interval) &&
        progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * progress.elapsedMilliseconds) return 'forecast-overdue'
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
