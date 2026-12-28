import type { BlockTransportRoute } from '../route-policy'
import {
  completionCost, conservativeDeliveryMilliseconds, estimateCompletion, estimateForRanking, estimateQueueMilliseconds,
  extrapolatesResponse, projectPace, INITIAL_BLOCK_MILLISECONDS,
  type DeliveryEstimate, type DeliveryLoad, type DeliveryProgress,
} from './completion'
import type { RescueTrace } from './observation'
import type { RescueCandidate } from './receive-window'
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
  | { basis: 'measured-queue'; current: number }
  | { basis: 'overlap' | 'reply-spacing' | 'live-prefix'; current: number; trial: number }

export type OutputDemand = Readonly<{ position: 'frontier' | 'tail'; bytes: number }>

export function preferCurrent(comparison: FrontierComparison, current: BlockTransportRoute, trial: BlockTransportRoute): boolean {
  return comparison.basis === 'measured-queue' ||
    completionCost(comparison.current, current) <= completionCost(comparison.trial, trial)
}

function forecastDeadline(initial: DeliveryEstimate): number {
  return HEDGE_DELAY_FACTOR * Math.max(initial.milliseconds, INITIAL_BLOCK_MILLISECONDS)
}

// A first fragment includes startup. Its pace can corroborate an existing
// forecast without becoming a rate sample or outranking another path.
export function prefixSupportsForecast(load: DeliveryLoad, bytes: number): boolean {
  if (!load.prefixMillisecondsPerByte) return false
  const projected = projectPace(load, bytes, load.prefixMillisecondsPerByte, 0)
  return projected < forecastDeadline(estimateCompletion(load, bytes))
}

// A lone reply has no bulk forecast against an effectively idle measured stream.
export function compareFrontier(stream: DeliveryLoad, alternative: DeliveryLoad, demand: OutputDemand): FrontierComparison | undefined {
  const { bytes } = demand
  const { sample } = alternative
  if (!('response' in sample) || !extrapolatesResponse(sample, bytes)) return
  const pace = sample.replyPair?.kind === 'timed' ? sample.replyPair.millisecondsPerByte : undefined
  const trialDuration = (millisecondsPerByte: number) => conservativeDeliveryMilliseconds({
    evidence: sample.kind, milliseconds: projectPace(alternative, bytes, millisecondsPerByte, sample.firstReceiptMilliseconds),
  })
  if (stream.sample.kind !== 'service') {
    if (!sample.replyPair || stream.sample.kind !== 'response' || !stream.prefixMillisecondsPerByte) return
    // The prefix already includes startup and silence. Do not charge them twice.
    const current = projectPace(stream, bytes, stream.prefixMillisecondsPerByte, 0)
    const trial = pace ? trialDuration(pace) : conservativeDeliveryMilliseconds(estimateCompletion(alternative, bytes))
    return { basis: 'live-prefix', current, trial }
  }
  const current = estimateCompletion(stream, bytes).milliseconds
  // A speculative last block cannot earn back a slow trial on later reads.
  if (pace) {
    const projected = demand.position === 'tail' ? pace : pace / TRIAL_RATE_HEADROOM
    return { basis: 'reply-spacing', current, trial: trialDuration(projected) }
  }

  // A short tail can support a faster ranking. A slower tail must
  // not give a lone reply more authority than no tail at all.
  if (alternative.prefixMillisecondsPerByte || (sample.partial?.bytesPerSecond ?? 0) > stream.sample.bytesPerSecond) return
  const queue = estimateQueueMilliseconds(stream)
  if (!sample.replyPair) {
    // The reservation cap can hide the entire observed latency. A trial
    // needs room for both that delay and the unobserved payload.
    const trial = conservativeDeliveryMilliseconds(estimateForRanking(alternative, bytes))
    const required = Math.max(stream.sample.firstReceiptMilliseconds, sample.incompleteStartupMilliseconds ?? 0, trial)
    if (queue <= required) {
      return { basis: 'measured-queue', current }
    }
    return
  }
  if (queue > stream.sample.firstReceiptMilliseconds) return
  // Against a measured stream require room for a hedge. Only the unobserved
  // payload needs that margin, not the startup already observed on this lane.
  const trial = conservativeDeliveryMilliseconds(estimateCompletion(alternative, bytes))
  const payload = Math.max(0, trial - sample.firstReceiptMilliseconds)
  return { basis: 'overlap', current, trial: trial + (HEDGE_DELAY_FACTOR - 1) * payload }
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
  progress: DeliveryProgress, initial: DeliveryEstimate, alternative: RescueCandidate,
): RescueReason | undefined {
  if (progress.completed || progress.elapsedMilliseconds < MINIMUM_RESCUE_MILLISECONDS) return
  const measured = alternative.evidence === 'service' || alternative.evidence === 'stale-service'
  const overdue = progress.remainingBytes > 0 && progress.remaining.evidence === 'service' &&
    progress.elapsedMilliseconds >= forecastDeadline(initial)
  // An idle stream can act on a confirmed forecast miss immediately.
  // A busy one would trade useful parallel work for a duplicate.
  const canRecoverEarly = overdue && measured && alternative.unfinishedBytes === 0
  if (progress.elapsedMilliseconds < alternative.milliseconds && !canRecoverEarly) return
  if (alternative.evidence === 'unknown') return bootstrapRescue(progress, initial, alternative)

  const cost = conservativeDeliveryMilliseconds(alternative)
  // Require a full delivery interval in savings. Charge uncertainty
  // once against the forecast, not again against the savings margin.
  const faster = progress.remaining.milliseconds > cost + alternative.milliseconds
  // Earlier work draining on the same lane only defers latency-based races.
  // Even an exhausted payload can still be missing its terminal frame.
  if (progress.remainingBytes > 0 && (measured || progress.unansweredMilliseconds >= cost) && faster) return 'faster-delivery'
  const silence = progress.carrierRetired ? HEDGE_DELAY_FACTOR * cost : Math.max(initial.milliseconds, HEDGE_DELAY_FACTOR * cost)
  if (progress.silentMilliseconds >= silence) return 'no-progress'

  // A missed bootstrap alone is normal on narrow links. Require measured
  // slow progress with most of the wait still ahead before a blind trial.
  if (!measured && overdue && progress.elapsedMilliseconds >= HEDGE_DELAY_FACTOR * cost &&
      progress.remaining.milliseconds > HEDGE_DELAY_FACTOR * progress.elapsedMilliseconds) return 'forecast-overdue'
}
