import type { BlockTransportRoute } from '../route-policy'
import {
  completionCost, conservativeDeliveryMilliseconds, estimateCompletion, estimateForRanking, estimateQueueMilliseconds,
  extrapolatesResponse, extrapolatesSize, fitsConsumptionWindow, projectPace, trialEstimate, INITIAL_BLOCK_MILLISECONDS,
  type DeliveryLoad,
} from './completion'
import { forecastDeadline, HEDGE_DELAY_FACTOR } from './exploration'

// A single interval can include scheduling jitter. Give the trial lane 50%
// rate headroom when comparing it with a measured stream.
const TRIAL_RATE_HEADROOM = 1.5

export type FrontierComparison =
  | { basis: 'measured-queue' | 'prefix-queue'; current: number }
  | { basis: 'overlap' | 'reply-spacing' | 'live-prefix'; current: number; trial: number }

export type ReadAheadDemand = Readonly<{ position: 'read-ahead'; bytes: number; distance: bigint; followingBytes: number }>
export type OutputDemand = Readonly<{ position: 'frontier'; bytes: number }> | ReadAheadDemand

export function preferCurrent(comparison: FrontierComparison, current: BlockTransportRoute, trial: BlockTransportRoute): boolean {
  return !('trial' in comparison) ||
    completionCost(comparison.current, current) <= completionCost(comparison.trial, trial)
}

// A long reader can afford to revalidate a path even if its last interval
// looked slow. Budget a failed trial and another delivery on the current path.
function canRecoverTrial(stream: DeliveryLoad, demand: OutputDemand): boolean {
  if (demand.position !== 'read-ahead' || stream.sample.kind !== 'service') return false
  const recovery = estimateCompletion({ ...stream, remainingBytes: 0 }, demand.bytes)
  return demand.followingBytes * 1000 / stream.sample.bytesPerSecond >= forecastDeadline(recovery)
}

// A first fragment includes startup. Its pace can corroborate an existing
// forecast without becoming a rate sample or outranking another path.
export function prefixSupportsForecast(load: DeliveryLoad, bytes: number): boolean {
  if (!load.prefixMillisecondsPerByte) return false
  const projected = projectPace(load, bytes, load.prefixMillisecondsPerByte, 0)
  return projected < forecastDeadline(estimateCompletion(load, bytes))
}

function comparePrefix(stream: DeliveryLoad, alternative: DeliveryLoad, bytes: number): FrontierComparison | undefined {
  const { sample } = alternative
  const pace = stream.prefixMillisecondsPerByte
  if (stream.sample.kind !== 'response' || !pace || !('response' in sample)) return
  // A first fragment includes startup and silence. It can defend a draining
  // queue against an isolated reply only if earlier replies corroborate it.
  const current = projectPace(stream, bytes, pace, 0)
  if (sample.replyPair) {
    const trial = conservativeDeliveryMilliseconds(trialEstimate(alternative, bytes))
    return { basis: 'live-prefix', current, trial }
  }
  if (stream.sample.replyPair && stream.sample.firstReceiptMilliseconds < sample.firstReceiptMilliseconds &&
    stream.remainingBytes * pace <= estimateForRanking(alternative, bytes).milliseconds) {
    return { basis: 'prefix-queue', current }
  }
}

export function compareFrontier(stream: DeliveryLoad, alternative: DeliveryLoad, demand: OutputDemand): FrontierComparison | undefined {
  const { bytes } = demand
  const { sample } = alternative
  if (!('response' in sample) || !extrapolatesResponse(sample, bytes)) return
  if (stream.sample.kind !== 'service') return comparePrefix(stream, alternative, bytes)
  // Read-ahead can overlap subsequent work on the measured lane. A single
  // trailing byte buys only its serialization time, never a free bulk trial.
  const following = demand.position === 'read-ahead' ? demand.followingBytes : 0
  const current = estimateCompletion(stream, bytes + following).milliseconds
  if (sample.replyPair && sample.replyPair.kind !== 'coalesced') {
    const margin = demand.position === 'frontier' ? TRIAL_RATE_HEADROOM : 1
    const trial = conservativeDeliveryMilliseconds(trialEstimate(alternative, bytes, margin))
    return { basis: 'reply-spacing', current, trial }
  }

  // A short tail can support a faster ranking. A slower tail must
  // not give a lone reply more authority than no tail at all.
  if (alternative.prefixMillisecondsPerByte || (sample.partial?.bytesPerSecond ?? 0) > stream.sample.bytesPerSecond) return
  const queue = estimateQueueMilliseconds(stream) + following * 1000 / stream.sample.bytesPerSecond
  if (!sample.replyPair) {
    // The reservation cap can hide the entire observed latency. A trial
    // needs room for both that delay and the unobserved payload.
    const trial = conservativeDeliveryMilliseconds(estimateForRanking(alternative, bytes))
    const required = Math.max(stream.sample.firstReceiptMilliseconds, sample.incompleteStartupMilliseconds ?? 0, trial)
    if (queue <= required || (demand.position === 'read-ahead' && !canRecoverTrial(stream, demand))) {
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

function measuredReadAhead(stream: DeliveryLoad, alternative: DeliveryLoad, demand: OutputDemand) {
  if (demand.position !== 'read-ahead' || stream.sample.kind !== 'service' || !('bytesPerSecond' in alternative.sample)) return
  return {
    rangeMilliseconds: estimateForRanking(stream, demand.bytes + demand.followingBytes).milliseconds,
    block: estimateForRanking(alternative, demand.bytes),
  }
}

export function fitsReadAhead(stream: DeliveryLoad, spare: DeliveryLoad, demand: ReadAheadDemand, aggregateRate: number): boolean {
  const estimate = estimateCompletion(spare, demand.bytes)
  if (!fitsConsumptionWindow(estimate, demand.bytes, demand.distance, aggregateRate)) return false
  // Buffered blocks can leave the cursor far behind the network. Compare
  // elapsed times here since route preference already determined the primary.
  const forecast = measuredReadAhead(stream, spare, demand)
  return !forecast || forecast.block.milliseconds <= forecast.rangeMilliseconds
}

export function probeWorthwhile(
  load: DeliveryLoad, alternative: DeliveryLoad, demand: OutputDemand, queuedBytes: number,
  route: BlockTransportRoute, trialRoute: BlockTransportRoute,
): boolean {
  if (canRecoverTrial(load, demand)) return true
  const forecast = measuredReadAhead(load, alternative, demand)
  if (forecast) {
    const trial = conservativeDeliveryMilliseconds(forecast.block)
    return completionCost(trial, trialRoute) < completionCost(forecast.rangeMilliseconds, route)
  }
  // Only a timed trial can count earlier eligible frontiers still outside
  // the receive window. A lone reply needs a head start already in flight.
  const stream = queuedBytes > 0 && 'replyPair' in alternative.sample && alternative.sample.replyPair?.kind === 'timed'
    ? { ...load, remainingBytes: load.remainingBytes + queuedBytes } : load
  const comparison = compareFrontier(stream, alternative, demand)
  // Independent frontiers can spend the shared probe grant once two older
  // readers are protected. They need not reserve a second delivery up front.
  if (comparison?.basis === 'overlap' && demand.position === 'frontier') {
    const trial = conservativeDeliveryMilliseconds(trialEstimate(alternative, demand.bytes))
    return completionCost(trial, trialRoute) < completionCost(comparison.current, route)
  }
  return !comparison || !preferCurrent(comparison, route, trialRoute)
}

// Overlap can confirm that a lane accepts more work even when staggered
// dispatch makes the interval unusable for predicting bulk throughput.
export function awaitingPair(sample: DeliveryLoad['sample']): boolean {
  return sample.kind === 'response' && !sample.replyPair && !sample.overlap
}

function pendingEvidence(load: DeliveryLoad, other: DeliveryLoad, bytes: number): boolean {
  if (load.sample.kind !== 'response' || load.prefixMillisecondsPerByte ||
    !extrapolatesSize(other.remainingBytes, bytes) || !extrapolatesResponse(other.sample, bytes)) return false
  if (load.remainingBytes > 0 && (awaitingPair(load.sample) || load.sample.replyPair?.kind === 'quantized')) return true
  if (other.prefixMillisecondsPerByte) return false
  if (load.sample.replyPair?.kind === 'timed') return trialEstimate(load, bytes).milliseconds > INITIAL_BLOCK_MILLISECONDS
  // Compare like-sized replies before giving a short stream time to start.
  // A fast idle path should not wait just because another lane is busy.
  const { response } = load.sample
  if (!awaitingPair(load.sample) || !response || other.sample.kind !== 'response' || !other.sample.response) return false
  return estimateForRanking({ ...other, remainingBytes: 0 }, response.bytes).milliseconds < response.milliseconds
}

export function evidenceDeadline(
  load: DeliveryLoad, other: DeliveryLoad, demand: OutputDemand, override: FrontierComparison | undefined, now: number,
): number | undefined {
  // A commit may reveal a much larger frontier just before a short stream
  // or a reply pair yields a measurement. Never restart the wait on wakeup.
  const started = override ? load.pendingStreamStarted : other.pendingStreamStarted
  if (started === undefined) return
  const deadline = started + INITIAL_BLOCK_MILLISECONDS
  if (deadline <= now) return
  if (!override) return pendingEvidence(load, other, demand.bytes) ? deadline : undefined
  // Only speculative reads can wait behind a preferred lane's current block.
  // An independent frontier should keep the measured path busy immediately.
  if (demand.position === 'read-ahead' && override.basis === 'measured-queue' && !load.prefixMillisecondsPerByte &&
    deadline - now < estimateCompletion(other, demand.bytes).milliseconds) return deadline
}
