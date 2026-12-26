// These forecasts guide browser admission without establishing authenticity or
// durable output. Their timing is a local policy, not an interoperability contract.
export const INITIAL_BLOCK_MILLISECONDS = 250
export const MINIMUM_SAMPLE_MILLISECONDS = 1
export const EVIDENCE_LIFETIME_MILLISECONDS = 1000
const MAXIMUM_ESTIMATE_MILLISECONDS = 60 * 60 * 1000
const RELAY_COST_FACTOR = 1.1
const STALE_EVIDENCE_COST_FACTOR = 2

export type ResponseSample = Readonly<{ bytes: number; milliseconds: number }>
type PartialService = Readonly<{ bytesPerSecond: number; firstReceiptMilliseconds: number; fraction: number }>
type ResponseEvidence = Readonly<{
  kind: 'response' | 'stale-response'
  response: ResponseSample | undefined
  firstReceiptMilliseconds: number
  partial?: PartialService
}>
export type DeliverySample =
  | { readonly kind: 'unknown' }
  | ResponseEvidence
  | { readonly kind: 'service' | 'stale-service'; readonly bytesPerSecond: number; readonly firstReceiptMilliseconds: number }

export interface DeliveryLoad {
  readonly remainingBytes: number
  readonly reservedMilliseconds: number
  readonly sample: DeliverySample
}

// Latency can guide nearby sizes. A bulk forecast needs more evidence
// when most requested bytes are outside the observed reply.
export function extrapolatesResponse(sample: DeliverySample, bytes: number): boolean {
  return 'response' in sample && bytes > 2 * (sample.response?.bytes ?? 0)
}

export interface DeliveryEstimate {
  readonly evidence: DeliverySample['kind']
  readonly milliseconds: number
}

export interface DeliveryProgress {
  readonly remainingBytes: number
  readonly awaitingFirstReceipt: boolean
  readonly completed: boolean
  readonly carrierRetired?: boolean
  readonly elapsedMilliseconds: number
  readonly silentMilliseconds: number
  readonly remaining: DeliveryEstimate
}

/** Only the request's own cost is reserved. Limit extrapolation from small
 * replies to the bootstrap cost without a discontinuity at the observed size. */
export function estimateUnqueued(sample: DeliverySample, bytes: number): number {
  if (sample.kind === 'unknown') return INITIAL_BLOCK_MILLISECONDS
  if ('bytesPerSecond' in sample) {
    return serviceTime(sample.firstReceiptMilliseconds, bytes, sample.bytesPerSecond)
  }
  return responseTime(sample, bytes, INITIAL_BLOCK_MILLISECONDS)
}

function responseTime(sample: ResponseEvidence, bytes: number, limit: number): number {
  const { response, firstReceiptMilliseconds } = sample
  if (!response) return Math.max(firstReceiptMilliseconds, INITIAL_BLOCK_MILLISECONDS)
  const scaled = response.milliseconds * bytes / response.bytes
  return Math.max(firstReceiptMilliseconds, Math.min(Math.max(limit, response.milliseconds), scaled))
}

/** For selection, cap only the extrapolation beyond observed latency. The
 * conservative queue reservation must not flatten dissimilar paths into ties. */
export function estimateForRanking(load: DeliveryLoad, bytes: number): DeliveryEstimate {
  const { sample } = load
  if (!('response' in sample) || !sample.response) return estimateCompletion(load, bytes)
  // Limit only the cost of the extra bytes beyond the complete response.
  const observed = Math.max(sample.firstReceiptMilliseconds, sample.response.milliseconds)
  const own = responseTime(sample, bytes, observed + INITIAL_BLOCK_MILLISECONDS)
  const estimate = estimateRemaining(load, bytes, own)
  const { partial } = sample
  if (!partial) return estimate
  // A tiny tail's inverse rate can grow as 1/bytes. Quadratic weighting
  // makes its influence vanish, especially for sizes beyond the observation.
  const weight = partial.fraction ** 2 * Math.min(1, sample.response.bytes / bytes)
  const queue = load.remainingBytes * 1000 / partial.bytesPerSecond
  const projected = serviceTime(Math.max(queue, partial.firstReceiptMilliseconds), bytes, partial.bytesPerSecond)
  return { evidence: sample.kind, milliseconds: estimate.milliseconds + weight * (projected - estimate.milliseconds) }
}

export function estimateQueueMilliseconds(load: DeliveryLoad): number {
  if (load.remainingBytes === 0) return 0
  const { sample } = load
  if ('bytesPerSecond' in sample) return boundedEstimate(load.remainingBytes * 1000 / sample.bytesPerSecond, 0)
  return boundedEstimate(load.reservedMilliseconds, 0)
}

export function estimateCompletion(load: DeliveryLoad, bytes: number): DeliveryEstimate {
  const { sample } = load
  const delay = 'bytesPerSecond' in sample ? sample.firstReceiptMilliseconds : estimateUnqueued(sample, bytes)
  return estimateRemaining(load, bytes, delay)
}

function serviceTime(delay: number, bytes: number, bytesPerSecond: number): number {
  return boundedEstimate(delay + Math.max(bytes, 1) * 1000 / bytesPerSecond, MINIMUM_SAMPLE_MILLISECONDS)
}

export function estimateRemaining(load: DeliveryLoad, bytes: number, delay: number): DeliveryEstimate {
  const queue = estimateQueueMilliseconds(load)
  // Response latency overlaps queued transmission; charging it for every
  // outstanding block would suppress useful high-latency, high-bandwidth lanes.
  const { sample } = load
  const milliseconds = 'bytesPerSecond' in sample
    ? serviceTime(Math.max(queue, delay), bytes, sample.bytesPerSecond)
    : boundedEstimate(queue + delay, MINIMUM_SAMPLE_MILLISECONDS)
  return { evidence: sample.kind, milliseconds }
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
