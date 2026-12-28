import type { BlockDemand, BlockLane } from '../lane-set'
import type { BlockReceiveWindow } from './receive-window'
import type { CreditWaitTrace, RescueTrace } from './observation'
import type { BlockRouteEligibility, BlockTransportRoute } from '../route-policy'
import { LanePerformance } from './performance'
import { LaneSampling } from './sampling'
import {
  INITIAL_BLOCK_MILLISECONDS, compareDelivery, completionCost, conservativeDeliveryMilliseconds, estimateForRanking,
  extrapolatesResponse, extrapolatesSize, fitsReadAhead, type DeliveryLoad,
} from './completion'
import {
  PROBE_INTERVAL_MILLISECONDS, compareFrontier, isExploratoryDispatch, preferCurrent,
  prefixSupportsForecast, type DispatchPurpose, type FrontierComparison, type OutputDemand, type RescueReason,
} from './exploration'

export interface ContentLane {
  readonly lane: BlockLane
  readonly laneEpoch: number
  readonly route: BlockTransportRoute
  readonly performance: LanePerformance
  readonly sampling: LaneSampling
  readonly receive: BlockReceiveWindow
  readonly unsubscribeReceive: () => void
  inflight: number
  failed: boolean
}
export type ContentPriority = 'preview' | 'download' | 'prefetch'

export interface ContentCapacity {
  readonly lastServed: () => number
  readonly readiness: () => 'ready' | 'network' | 'consumer'
  readonly acquire: () => (() => void) | undefined
}

export interface ContentWork {
  readonly capacity?: ContentCapacity
  /** Newly assembled sealed-object bytes; not authenticated output or resumable coverage. */
  readonly onReceive?: (objectBytes: number) => void
  readonly demand: BlockDemand
  readonly routes: BlockRouteEligibility
  readonly signal: AbortSignal
  readonly priority: ContentPriority
  /** Zero identifies a consumer's output frontier; positive distance is bounded read-ahead. */
  readonly distance: () => bigint
}
export type FrontierOverride = FrontierComparison & { readonly rankedLaneId: number; readonly rankedLaneEpoch: number }
type LaneChoice = {
  readonly lane: ContentLane
  readonly frontier?: FrontierOverride
}

export type ContentAssignment<T extends ContentWork> = LaneChoice & { readonly work: T } & (
  | { readonly purpose: Exclude<DispatchPurpose, 'rescue'> }
  | { readonly purpose: 'rescue'; readonly reason: import('./exploration').RescueReason }
)

type SelectionDeadline = { readonly kind: 'deadline'; readonly at: number }
export type ContentSelection<T extends ContentWork> =
  | { readonly kind: 'dispatch'; readonly assignment: ContentAssignment<T> }
  | SelectionDeadline
  | { readonly kind: 'blocked' }

export function demandBytes(demand: BlockDemand): number {
  const range = demand.descriptor.geometry.blockPlaintext(demand.localBlockIndex)
  return Number(range.end - range.start)
}

export function orderedContentLanes(
  lanes: readonly ContentLane[], work: ContentWork,
): ContentLane[] {
  const bytes = demandBytes(work.demand)
  return lanes.filter(candidate => work.routes.allows(candidate.route))
    .map(lane => {
      const estimate = estimateForRanking(lane.receive.load(), bytes)
      return { lane, estimate, cost: completionCost(conservativeDeliveryMilliseconds(estimate), lane.route) }
    })
    .sort((left, right) => Number(left.lane.failed) - Number(right.lane.failed) ||
      compareDelivery(left.estimate, right.estimate) || left.cost - right.cost ||
      left.lane.inflight - right.lane.inflight || left.lane.lane.id - right.lane.lane.id)
    .map(candidate => candidate.lane)
}

// An ordinary ranking can favor a quick small reply that has no authority
// to overtake a moving stream. Only wait for credit on a justified rescue.
export function selectRescue(
  lanes: readonly ContentLane[], work: ContentWork, eligible: (lane: ContentLane) => boolean,
  decide: (lane: ContentLane) => RescueReason | undefined,
  trace?: RescueTrace,
): { lane: ContentLane; reason: RescueReason } | undefined {
  let fallback: ContentLane | undefined
  let hasCandidate = false
  for (const lane of orderedContentLanes(lanes, work)) {
    if (!eligible(lane)) continue
    hasCandidate = true
    const reason = decide(lane)
    if (reason === 'forecast-overdue') fallback ??= lane
    else if (reason !== undefined) return { lane, reason }
  }
  if (fallback) return { lane: fallback, reason: 'forecast-overdue' }
  if (trace) trace.firstBlocker ??= hasCandidate ? 'no-longer-justified' : 'no-candidate'
  return undefined
}

// Overlap can confirm that a lane accepts more work even when staggered
// dispatch makes the interval unusable for predicting bulk throughput.
function awaitingPair(sample: DeliveryLoad['sample']): boolean {
  return sample.kind === 'response' && !sample.replyPair && !sample.overlap
}

function awaitingSmallReply(lane: ContentLane, bytes: number, now: number): boolean {
  if (!lane.receive.unfinishedBytes || !extrapolatesSize(lane.performance.pendingBytes, bytes)) return false
  const { sample } = lane.receive.load(now)
  return sample.kind === 'unknown' || (awaitingPair(sample) && extrapolatesResponse(sample, bytes))
}

const NEXT_OUTPUT_BLOCK = 1n

// Deeper reads and nonterminal read-ahead remain available for exploration.
function outputDemand(item: ContentWork): OutputDemand | undefined {
  const distance = item.distance()
  if (distance === 0n) return { position: 'frontier', bytes: demandBytes(item.demand) }
  if (distance === NEXT_OUTPUT_BLOCK && item.demand.localBlockIndex + 1n === item.demand.descriptor.geometry.blockCount) {
    return { position: 'tail', bytes: demandBytes(item.demand) }
  }
}

function frontierOverride(
  ranked: ContentLane, load: DeliveryLoad, candidate: ContentLane, other: DeliveryLoad, demand: OutputDemand,
): FrontierComparison | undefined {
  const costs = compareFrontier(other, load, demand)
  if (costs && preferCurrent(costs, candidate.route, ranked.route)) return costs
  if (!load.prefixMillisecondsPerByte) return
  // Queue reservations can put the live prefix first. Compare the same
  // evidence regardless of which path won the provisional ranking.
  const reverse = compareFrontier(load, other, demand)
  if (reverse?.basis === 'live-prefix' && !preferCurrent(reverse, ranked.route, candidate.route)) {
    return { basis: reverse.basis, current: reverse.trial, trial: reverse.current }
  }
}

function evidenceDeadline(load: DeliveryLoad, other: DeliveryLoad, bytes: number): number {
  // A commit may reveal a much larger frontier just before a short stream
  // or a reply pair yields a measurement. Never restart the wait on wakeup.
  if (load.sample.kind !== 'response' || load.prefixMillisecondsPerByte || other.pendingStreamStarted === undefined ||
    !extrapolatesSize(other.remainingBytes, bytes) || !extrapolatesResponse(other.sample, bytes)) return Infinity
  const pair = load.sample.replyPair
  const pendingPair = awaitingPair(load.sample) && load.remainingBytes > 0
  const slowTrial = pair?.kind === 'timed' && pair.millisecondsPerByte * bytes > INITIAL_BLOCK_MILLISECONDS
  return pendingPair || (slowTrial && !other.prefixMillisecondsPerByte)
    ? other.pendingStreamStarted + INITIAL_BLOCK_MILLISECONDS : Infinity
}

function primaryLane(ordered: readonly ContentLane[], item: ContentWork, now: number): LaneChoice | SelectionDeadline | undefined {
  const first = ordered[0]
  if (!first) return
  const demand = ordered.length > 1 ? outputDemand(item) : undefined
  if (!demand) return { lane: first }
  const { bytes } = demand
  const load = first.receive.load(now)
  if (!extrapolatesResponse(load.sample, bytes)) return { lane: first }
  // Waiting for reply spacing can reveal a faster path, but a lone small
  // reply must not displace a ready direct leader already on pace.
  if (ordered.every(lane => awaitingSmallReply(lane, bytes, now))) {
    if (first.failed || first.route !== 'direct' || !first.receive.available || !prefixSupportsForecast(load, bytes)) return
    return { lane: first }
  }
  let deadline = Infinity
  for (const lane of ordered) {
    if (lane === first || lane.failed !== first.failed) continue
    const other = lane.receive.load(now)
    const costs = frontierOverride(first, load, lane, other, demand)
    if (costs) {
      return { lane, frontier: { ...costs, rankedLaneId: first.lane.id, rankedLaneEpoch: first.laneEpoch } }
    }
    deadline = Math.min(deadline, evidenceDeadline(load, other, bytes))
  }
  if (deadline > now && Number.isFinite(deadline)) return { kind: 'deadline', at: deadline }
  return { lane: first }
}

// Earlier frontiers can be waiting outside a full receive window. Only their
// eligible work can delay this file if it waits for the same lane.
function waitingFrontierBytes<T extends ContentWork>(
  work: readonly T[], item: T, primary: ContentLane, eligible: (lane: ContentLane, work: T) => boolean,
): number {
  if (primary.receive.available || item.distance() !== 0n) return 0
  let bytes = 0
  for (const earlier of work) {
    if (earlier === item) break
    if (earlier.distance() === 0n && earlier.routes.allows(primary.route) && eligible(primary, earlier)) {
      bytes += demandBytes(earlier.demand)
    }
  }
  return bytes
}

function probeCandidates(
  lanes: readonly ContentLane[], primary: ContentLane, item: ContentWork, now: number, queuedBytes: number,
): ContentLane[] {
  const demand = outputDemand(item)
  const load = demand && primary.receive.load(now)
  return lanes.filter(lane => {
    if (lane === primary || !lane.receive.available || lane.failed || lane.performance.pendingBytes !== 0) return false
    if (!demand || !load) return true
    // Only timed replies can compete on projected queue cost. A lone reply
    // still needs a head start backed by bytes already assigned to the stream.
    const alternative = lane.receive.load(now)
    const stream = queuedBytes > 0 && 'replyPair' in alternative.sample && alternative.sample.replyPair?.kind === 'timed'
      ? { ...load, remainingBytes: load.remainingBytes + queuedBytes } : load
    const comparison = compareFrontier(stream, alternative, demand)
    if (comparison?.basis === 'measured-queue') return false
    return comparison?.basis !== 'reply-spacing' || !preferCurrent(comparison, primary.route, lane.route)
  }).sort((left, right) => (left.performance.lastAttempt ?? -Infinity) - (right.performance.lastAttempt ?? -Infinity))
}

function probeOpportunity(lane: ContentLane, primary: ContentLane, item: ContentWork, priority: ContentPriority | undefined,
  now: number, globalDue: number): { at: number; purpose: 'probe' | 'sample' } {
  const bytes = demandBytes(item.demand)
  if (item.priority === priority && lane.sampling.available(bytes, now)) {
    return { at: now, purpose: 'sample' }
  }
  let previous = lane.performance.lastAttempt
  if (primary.receive.load().sample.kind === 'service') {
    // A recent small file did not test bulk delivery. Retain the shared budget.
    const { sample } = lane.receive.load()
    if ('response' in sample && sample.response && extrapolatesResponse(sample, bytes)) return { at: globalDue, purpose: 'probe' }
    // Only later reads can absorb a new trial without risking the next output.
    if (item.distance() > NEXT_OUTPUT_BLOCK) previous = lane.receive.probeCooldownStart
  }
  const laneDue = previous === undefined ? now : previous + PROBE_INTERVAL_MILLISECONDS
  return { at: Math.max(globalDue, laneDue), purpose: 'probe' }
}

const PRIMARY_FRONTIER_RESERVE = 2

function exploratoryWork<T extends ContentWork>(work: readonly T[], active: Iterable<ContentWork>): T[] {
  // One ordered reader has only one frontier. Reserve the current and next
  // independent frontiers for normal allocation; later readers can sample a
  // path even when a sustained file batch replenishes its queue one at a time.
  const frontiers = [...active, ...work].filter(item =>
    item.priority === work[0]?.priority && item.distance() === 0n)
  const reserved = new Set(frontiers.slice(0, PRIMARY_FRONTIER_RESERVE))
  return work.map((item, index) => ({ item, index, distance: item.distance() }))
    .filter(({ item, distance }) => distance > 0n || (item.priority !== 'preview' && !reserved.has(item)))
    .sort((left, right) => {
      if (left.distance === right.distance) return right.index - left.index
      return left.distance > right.distance ? -1 : 1
    })
    .map(({ item }) => item)
}

/** One receiver allocation owner assigns unique queued blocks before reserving lane bytes. */
export class ContentAllocation {
  #lastProbe: number | undefined
  readonly #active = new Map<ContentWork, DispatchPurpose>()

  select<T extends ContentWork & { readonly creditWaitTrace?: CreditWaitTrace }>(
    work: readonly T[], lanes: readonly ContentLane[], now: number,
    eligible: (lane: ContentLane, work: T) => boolean,
  ): ContentSelection<T> {
    const primaryFor = (item: T) => {
      const ordered = orderedContentLanes(lanes, item).filter(lane => eligible(lane, item))
      const primary = primaryLane(ordered, item, now)
      if (!primary || 'kind' in primary || primary.lane.receive.available) return primary
      if (item.distance() === 0n) {
        item.creditWaitTrace?.observe(now, ordered, primary.lane, primary.frontier)
        return primary
      }
      const aggregateRate = ordered.reduce((rate, lane) => {
        const sample = lane.receive.load().sample
        return rate + (sample.kind === 'service' ? sample.bytesPerSecond : 0)
      }, 0)
      const spare = ordered.find(lane => lane.receive.available &&
        fitsReadAhead(lane.receive.estimateCompletion(demandBytes(item.demand)), demandBytes(item.demand), item.distance(), aggregateRate))
      return spare ? { lane: spare } : primary
    }
    const probe = this.#probe(work, lanes, now, eligible)
    if (probe.kind === 'dispatch') return probe
    let next = probe
    for (const item of work) {
      const choice = primaryFor(item)
      if (!choice) continue
      if ('kind' in choice) {
        if (next.kind === 'blocked' || choice.at < next.at) next = choice
      } else if (choice.lane.receive.available) return { kind: 'dispatch', assignment: { work: item, ...choice, purpose: 'content' } }
    }
    return next
  }

  #probe<T extends ContentWork>(
    work: readonly T[], lanes: readonly ContentLane[], now: number,
    eligible: (lane: ContentLane, work: T) => boolean,
  ): ContentSelection<T> {
    if (lanes.length < 2 || [...this.#active.values()].some(isExploratoryDispatch) || !lanes.some(lane => lane.inflight > 0)) {
      return { kind: 'blocked' }
    }
    const globalDue = this.#lastProbe === undefined ? now : this.#lastProbe + PROBE_INTERVAL_MILLISECONDS
    let nextDue = Infinity
    for (const item of exploratoryWork(work, this.#active.keys())) {
      const candidates = orderedContentLanes(lanes, item).filter(lane => eligible(lane, item))
      const choice = primaryLane(candidates, item, now)
      if (!choice || 'kind' in choice) continue
      const { lane: primary } = choice
      const queuedBytes = waitingFrontierBytes(work, item, primary, eligible)
      for (const lane of probeCandidates(candidates, primary, item, now, queuedBytes)) {
        const opportunity = probeOpportunity(lane, primary, item, work[0]?.priority, now, globalDue)
        if (opportunity.at <= now) return { kind: 'dispatch', assignment: { work: item, lane, purpose: opportunity.purpose } }
        nextDue = Math.min(nextDue, opportunity.at)
      }
    }
    // Only time-blocked, otherwise eligible work needs a deadline. Capacity and
    // route changes have their own events, so idle paths never need polling.
    return Number.isFinite(nextDue) ? { kind: 'deadline', at: nextDue } : { kind: 'blocked' }
  }

  started(work: ContentWork, purpose: DispatchPurpose, now: number): void {
    if (isExploratoryDispatch(purpose)) this.#lastProbe = now
    this.#active.set(work, purpose)
  }

  completed(work: ContentWork): void {
    this.#active.delete(work)
  }
}
