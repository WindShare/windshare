import {
  conservativeDeliveryMilliseconds, estimateCompletion, estimateQueueMilliseconds,
  extrapolatesResponse, projectPace, INITIAL_BLOCK_MILLISECONDS,
  type DeliveryEstimate, type DeliveryLoad, type DeliveryProgress,
} from './completion'
import type { RescueTrace } from './observation'
import type { ContentCapacity } from './selection'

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

// A single interval can include scheduling jitter. Give the trial lane 50%
// rate headroom when comparing it with a measured stream.
const TRIAL_RATE_HEADROOM = 1.5

export type FrontierComparison =
  | { basis: 'measured-startup'; current: number }
  | { basis: 'overlap' | 'reply-spacing' | 'live-prefix'; current: number; trial: number }

// A lone reply has no bulk forecast against an effectively idle measured stream.
export function compareFrontier(stream: DeliveryLoad, alternative: DeliveryLoad, bytes: number): FrontierComparison | undefined {
  const { sample } = alternative
  if (!('response' in sample) || !extrapolatesResponse(sample, bytes)) return
  const pace = sample.replyMillisecondsPerByte
  const trialDuration = (millisecondsPerByte: number) => conservativeDeliveryMilliseconds({
    evidence: sample.kind, milliseconds: projectPace(alternative, bytes, millisecondsPerByte, sample.firstReceiptMilliseconds),
  })
  if (stream.sample.kind !== 'service') {
    if (!pace || stream.sample.kind !== 'response' || !stream.prefixMillisecondsPerByte) return
    // The prefix already includes startup and silence. Do not charge them twice.
    const current = projectPace(stream, bytes, stream.prefixMillisecondsPerByte, 0)
    return { basis: 'live-prefix', current, trial: trialDuration(pace) }
  }
  const current = estimateCompletion(stream, bytes).milliseconds
  if (pace) return { basis: 'reply-spacing', current, trial: trialDuration(pace / TRIAL_RATE_HEADROOM) }

  // Live or partial delivery already has its own evidence in the ranking.
  if (sample.partial || alternative.prefixMillisecondsPerByte) return
  const queue = estimateQueueMilliseconds(stream)
  if (!sample.overlap) {
    // A trial needs a head start. Expired small replies can make the
    // smoothed delay shorter than the only first fragment we still have.
    const startup = Math.max(sample.firstReceiptMilliseconds, sample.incompleteStartupMilliseconds ?? 0)
    if (queue <= Math.max(stream.sample.firstReceiptMilliseconds, startup)) {
      return { basis: 'measured-startup', current }
    }
    return
  }
  if (queue > stream.sample.firstReceiptMilliseconds) return
  // Concurrent replies without a usable interval can compete by the no-progress deadline.
  const trial = HEDGE_DELAY_FACTOR * conservativeDeliveryMilliseconds(estimateCompletion(alternative, bytes))
  return { basis: 'overlap', current, trial }
}

export function rescueDecision(
  progress: DeliveryProgress, initial: DeliveryEstimate, alternative: DeliveryEstimate,
): RescueReason | undefined {
  // Expiry increases the savings required to duplicate work. It cannot restart
  // the physical startup grace period while the primary trickles.
  if (progress.completed || progress.elapsedMilliseconds < Math.max(MINIMUM_RESCUE_MILLISECONDS, alternative.milliseconds)) return
  if (alternative.evidence === 'unknown') {
    // A retired carrier can no longer realize its original queue forecast.
    const deadline = progress.carrierRetired ? alternative.milliseconds : Math.max(initial.milliseconds, alternative.milliseconds)
    return progress.silentMilliseconds >= HEDGE_DELAY_FACTOR * deadline ? 'bootstrap-overdue' : undefined
  }

  const cost = conservativeDeliveryMilliseconds(alternative)
  const measured = alternative.evidence === 'service' || alternative.evidence === 'stale-service'
  // Earlier work draining on the same lane only defers latency-based races.
  // Even an exhausted payload can still be missing its terminal frame.
  if (progress.remainingBytes > 0 && (measured || progress.unansweredMilliseconds >= cost) &&
      progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * cost) return 'faster-delivery'
  const silence = progress.carrierRetired ? HEDGE_DELAY_FACTOR * cost : Math.max(initial.milliseconds, HEDGE_DELAY_FACTOR * cost)
  if (progress.silentMilliseconds >= silence) return 'no-progress'

  // A missed bootstrap alone is normal on narrow links. Require measured
  // slow progress with most of the wait still ahead before a blind trial.
  if (!measured && progress.remaining.evidence === 'service' && progress.remainingBytes > 0 &&
      progress.elapsedMilliseconds >= HEDGE_DELAY_FACTOR * Math.max(initial.milliseconds, INITIAL_BLOCK_MILLISECONDS, cost) &&
      progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * progress.elapsedMilliseconds) return 'forecast-overdue'
}
