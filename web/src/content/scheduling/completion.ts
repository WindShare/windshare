// These forecasts guide browser admission without establishing authenticity or
// durable output. Their timing is a local policy, not an interoperability contract.
export const INITIAL_BLOCK_MILLISECONDS = 250
export const MINIMUM_SAMPLE_MILLISECONDS = 1
export const EVIDENCE_LIFETIME_MILLISECONDS = 1000
const MAXIMUM_ESTIMATE_MILLISECONDS = 60 * 60 * 1000
const RELAY_COST_FACTOR = 1.1
const STALE_EVIDENCE_COST_FACTOR = 2

export type DeliverySample =
  | { readonly kind: 'unknown' }
  | { readonly kind: 'latency' | 'stale-latency'; readonly observedBytes: number; readonly startupMilliseconds: number }
  | { readonly kind: 'recent' | 'stale'; readonly bytesPerSecond: number; readonly startupMilliseconds: number }

export interface DeliveryLoad {
  readonly remainingBytes: number
  readonly pendingResponses: number
  readonly sample: DeliverySample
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

/** A quick small reply cannot promise the same latency for an unseen size. */
export function estimateStartup(sample: DeliverySample, bytes: number): number {
  if (sample.kind === 'unknown') return INITIAL_BLOCK_MILLISECONDS
  if ('observedBytes' in sample && bytes > sample.observedBytes) {
    return Math.max(sample.startupMilliseconds, INITIAL_BLOCK_MILLISECONDS)
  }
  return sample.startupMilliseconds
}

export function estimateQueueMilliseconds(load: DeliveryLoad): number {
  if (load.remainingBytes === 0) return 0
  const { sample } = load
  if ('bytesPerSecond' in sample) return boundedEstimate(load.remainingBytes * 1000 / sample.bytesPerSecond, 0)
  // Without a service interval, charge a finite reservation per outstanding
  // response. A tiny reply tells us nothing about the cost of the next byte.
  const response = sample.kind === 'unknown' ? INITIAL_BLOCK_MILLISECONDS : sample.startupMilliseconds
  return boundedEstimate(load.pendingResponses * response, 0)
}

export function estimateCompletion(load: DeliveryLoad, bytes: number): DeliveryEstimate {
  return estimateRemaining(load, bytes, estimateStartup(load.sample, bytes))
}

export function estimateRemaining(load: DeliveryLoad, bytes: number, startup: number): DeliveryEstimate {
  const queue = estimateQueueMilliseconds(load)
  // Response latency overlaps queued transmission; charging it for every
  // outstanding block would suppress useful high-latency, high-bandwidth lanes.
  const { sample } = load
  const milliseconds = 'bytesPerSecond' in sample
    ? Math.max(queue, startup) + Math.max(bytes, 1) * 1000 / sample.bytesPerSecond
    : queue + startup
  return { evidence: load.sample.kind, milliseconds: boundedEstimate(milliseconds, MINIMUM_SAMPLE_MILLISECONDS) }
}

function boundedEstimate(milliseconds: number, minimum: number): number {
  return Math.min(MAXIMUM_ESTIMATE_MILLISECONDS, Math.max(minimum, milliseconds))
}

export function completionCost(milliseconds: number, route: 'direct' | 'application-relay' | 'turn'): number {
  return route === 'direct' ? milliseconds : milliseconds * RELAY_COST_FACTOR
}

export function isStale(evidence: DeliveryEstimate['evidence']): boolean {
  return evidence === 'stale' || evidence === 'stale-latency'
}

/** Old observations can justify one bounded revalidation, never a fresh pipeline. */
export function conservativeDeliveryMilliseconds(estimate: DeliveryEstimate): number {
  return boundedEstimate(estimate.milliseconds * (isStale(estimate.evidence) ? STALE_EVIDENCE_COST_FACTOR : 1), MINIMUM_SAMPLE_MILLISECONDS)
}

/** Only spare capacity predicted to finish before consumption may take read-ahead. */
export function fitsReadAhead(estimate: DeliveryEstimate, bytes: number, distance: bigint, aggregateRate: number): boolean {
  return distance > 0n && estimate.evidence === 'recent' && aggregateRate > 0 &&
    estimate.milliseconds <= Number(distance) * bytes * 1000 / aggregateRate
}

export function compareDelivery(left: DeliveryEstimate, right: DeliveryEstimate): number {
  return Number(left.evidence === 'unknown') - Number(right.evidence === 'unknown')
}
