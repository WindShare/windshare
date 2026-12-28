// These forecasts guide browser admission without establishing authenticity or
// durable output. Their timing is a local policy, not an interoperability contract.
export const INITIAL_BLOCK_MILLISECONDS = 250
export const MINIMUM_SAMPLE_MILLISECONDS = 1
export const EVIDENCE_LIFETIME_MILLISECONDS = 1000
const MAXIMUM_ESTIMATE_MILLISECONDS = 60 * 60 * 1000
const RELAY_COST_FACTOR = 1.1
const STALE_EVIDENCE_COST_FACTOR = 2

export type ResponseSample = Readonly<{ bytes: number; milliseconds: number }>
export type ReplyPair =
  | { readonly kind: 'timed'; readonly millisecondsPerByte: number }
  | { readonly kind: 'quantized'; readonly millisecondsPerByte: number }
  | { readonly kind: 'coalesced' }
type PartialService = Readonly<{ bytesPerSecond: number; firstReceiptMilliseconds: number; fraction: number }>
type ResponseEvidence = Readonly<{
  kind: 'response' | 'stale-response'
  response: ResponseSample | undefined
  incompleteStartupMilliseconds?: number
  firstReceiptMilliseconds: number
  overlap: Readonly<{ baseMilliseconds: number; extraMilliseconds: number; bytes: number }> | undefined
  replyPair?: ReplyPair
  partial?: PartialService
}>
export type DeliverySample =
  | { readonly kind: 'unknown' }
  | ResponseEvidence
  | Readonly<{
    kind: 'service' | 'stale-service'
    bytesPerSecond: number
    startupMilliseconds: number
    minimumReceiptMilliseconds: number
    firstReceiptMilliseconds: number
  }>

export interface DeliveryLoad {
  readonly remainingBytes: number
  readonly reservedMilliseconds: number
  readonly sample: DeliverySample
  readonly prefixMillisecondsPerByte?: number
  readonly pendingStreamStarted?: number
}

// Latency can guide nearby sizes while the sample covers at least half the demand.
export function extrapolatesSize(sampleBytes: number, bytes: number): boolean {
  return bytes > 2 * sampleBytes
}

export function extrapolatesResponse(sample: DeliverySample, bytes: number): boolean {
  return 'response' in sample && extrapolatesSize(sample.response?.bytes ?? 0, bytes)
}

export interface DeliveryEstimate {
  readonly evidence: DeliverySample['kind']
  readonly milliseconds: number
}

export interface DeliveryProgress {
  readonly remainingBytes: number
  readonly unansweredMilliseconds: number
  readonly completed: boolean
  readonly carrierRetired?: boolean
  readonly elapsedMilliseconds: number
  readonly silentMilliseconds: number
  readonly remaining: DeliveryEstimate
}

/** Startup overlaps queued work. Only receipts retire the serial part,
 * even if an earlier request has missed its forecast. */
export type DeliveryCost = Readonly<{ startupMilliseconds: number; workMilliseconds: number }>

export function requestCost(sample: DeliverySample, bytes: number): DeliveryCost {
  if (sample.kind === 'unknown') return { startupMilliseconds: 0, workMilliseconds: INITIAL_BLOCK_MILLISECONDS }
  if ('bytesPerSecond' in sample) {
    return { startupMilliseconds: sample.startupMilliseconds,
      workMilliseconds: boundedEstimate(Math.max(bytes, 1) * 1000 / sample.bytesPerSecond, 0) }
  }
  return responseCost(sample, bytes, INITIAL_BLOCK_MILLISECONDS)
}

function responseCost(sample: ResponseEvidence, bytes: number, limit: number): DeliveryCost {
  const { response, firstReceiptMilliseconds, overlap } = sample
  if (!response) return { startupMilliseconds: 0, workMilliseconds: Math.max(firstReceiptMilliseconds, INITIAL_BLOCK_MILLISECONDS) }
  const scaled = response.milliseconds * bytes / response.bytes
  const total = Math.max(firstReceiptMilliseconds, Math.min(Math.max(limit, response.milliseconds), scaled))
  let startupMilliseconds = 0
  if (overlap) {
    // Each extra byte displaces one observed byte's share of the common
    // wait. A full sample of unseen work needs an independent reservation.
    const excess = Math.max(0, bytes - response.bytes)
    const share = Math.max(0, 1 - excess / response.bytes)
    const work = Math.max(MINIMUM_SAMPLE_MILLISECONDS, overlap.extraMilliseconds * bytes / overlap.bytes)
    startupMilliseconds = share * Math.min(overlap.baseMilliseconds, Math.max(0, total - work))
  }
  return { startupMilliseconds, workMilliseconds: total - startupMilliseconds }
}

/** For selection, cap only the extrapolation beyond observed latency. The
 * conservative queue reservation must not flatten dissimilar paths into ties. */
export function estimateForRanking(load: DeliveryLoad, bytes: number): DeliveryEstimate {
  const { sample } = load
  if ('bytesPerSecond' in sample) {
    // A stream can establish service before we have seen a small reply.
    // Don't outrank an observed short reply on an inferred latency alone.
    const estimate = estimateCompletion(load, bytes)
    return { ...estimate, milliseconds: Math.max(estimate.milliseconds, sample.minimumReceiptMilliseconds) }
  }
  if (!('response' in sample) || !sample.response) return estimateCompletion(load, bytes)
  // Limit only the cost of the extra bytes beyond the complete response.
  const observed = Math.max(sample.firstReceiptMilliseconds, sample.response.milliseconds)
  const own = responseCost(sample, bytes, observed + INITIAL_BLOCK_MILLISECONDS)
  const estimate = queuedEstimate(load, own)
  const { partial } = sample
  if (!partial) return estimate
  // A tiny tail's inverse rate can grow as 1/bytes. Quadratic weighting
  // makes its influence vanish, especially for sizes beyond the observation.
  const weight = partial.fraction ** 2 * Math.min(1, sample.response.bytes / bytes)
  const projected = projectPace(load, bytes, 1000 / partial.bytesPerSecond, partial.firstReceiptMilliseconds)
  return { evidence: sample.kind, milliseconds: estimate.milliseconds + weight * (projected - estimate.milliseconds) }
}

export function estimateQueueMilliseconds(load: DeliveryLoad): number {
  if (load.remainingBytes === 0) return 0
  const { sample } = load
  if ('bytesPerSecond' in sample) return boundedEstimate(load.remainingBytes * 1000 / sample.bytesPerSecond, 0)
  return boundedEstimate(load.reservedMilliseconds, 0)
}

export function estimateCompletion(load: DeliveryLoad, bytes: number): DeliveryEstimate {
  return queuedEstimate(load, requestCost(load.sample, bytes))
}

// The admission reservation is capped so one cold request cannot monopolize
// a lane. Only an independently timed interval can justify a longer forecast.
export function trialEstimate(load: DeliveryLoad, bytes: number, rateFactor = 1): DeliveryEstimate {
  const { sample } = load
  if (!('response' in sample) || !extrapolatesResponse(sample, bytes)) return estimateCompletion(load, bytes)
  const pair = sample.replyPair
  if (!pair || pair.kind === 'coalesced') return estimateCompletion(load, bytes)
  const duration = projectPace(load, bytes, pair.millisecondsPerByte / rateFactor, sample.firstReceiptMilliseconds)
  // Adjacent ticks can be arbitrarily close in real time. They can support
  // trying a fast lane, but cannot prove that a small reply serialized slowly.
  const milliseconds = pair.kind === 'quantized' ? Math.min(duration, estimateForRanking(load, bytes).milliseconds) : duration
  return { evidence: sample.kind, milliseconds }
}

// A provisional pace can reveal a hidden backlog, but cannot retire a frozen reservation.
export function projectPace(load: DeliveryLoad, bytes: number, millisecondsPerByte: number, startupMilliseconds: number): number {
  const queue = Math.max(estimateQueueMilliseconds(load), millisecondsPerByte * load.remainingBytes)
  const workMilliseconds = Math.max(MINIMUM_SAMPLE_MILLISECONDS, millisecondsPerByte * bytes)
  return finishAfter(queue, { startupMilliseconds, workMilliseconds })
}

export function finishAfter(queue: number, cost: DeliveryCost): number {
  return boundedEstimate(Math.max(queue, cost.startupMilliseconds) + cost.workMilliseconds, 0)
}

export function queuedEstimate(load: DeliveryLoad, cost: DeliveryCost): DeliveryEstimate {
  const milliseconds = Math.max(MINIMUM_SAMPLE_MILLISECONDS, finishAfter(estimateQueueMilliseconds(load), cost))
  return { evidence: load.sample.kind, milliseconds }
}

function boundedEstimate(milliseconds: number, minimum: number): number {
  return Math.min(MAXIMUM_ESTIMATE_MILLISECONDS, Math.max(minimum, milliseconds))
}

export function completionCost(milliseconds: number, route: 'direct' | 'application-relay' | 'turn'): number {
  return route === 'direct' ? milliseconds : milliseconds * RELAY_COST_FACTOR
}

export function isStale(evidence: DeliveryEstimate['evidence']): boolean {
  return evidence === 'stale-service' || evidence === 'stale-response'
}

/** Old observations can justify one bounded revalidation, never a fresh pipeline. */
export function conservativeDeliveryMilliseconds(estimate: DeliveryEstimate): number {
  return boundedEstimate(estimate.milliseconds * (isStale(estimate.evidence) ? STALE_EVIDENCE_COST_FACTOR : 1), MINIMUM_SAMPLE_MILLISECONDS)
}

/** Only spare capacity predicted to finish before consumption may take read-ahead. */
export function fitsReadAhead(estimate: DeliveryEstimate, bytes: number, distance: bigint, aggregateRate: number): boolean {
  return distance > 0n && estimate.evidence === 'service' && aggregateRate > 0 &&
    estimate.milliseconds <= Number(distance) * bytes * 1000 / aggregateRate
}

export function compareDelivery(left: DeliveryEstimate, right: DeliveryEstimate): number {
  return Number(left.evidence === 'unknown') - Number(right.evidence === 'unknown')
}
