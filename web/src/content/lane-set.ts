import { withAbortSignals } from '../contracts/cancellation'
import { BandwidthWaitError } from '../contracts/capacity'
import { ContentAttemptLifetimes } from './scheduling/attempt-lifetimes'
import { BlockAttempts, type BlockRetryDecision } from './scheduling/attempts'
import { LanePerformance } from './scheduling/performance'
import { LaneSampling, type SamplingEvidence, type SamplingOutcome } from './scheduling/sampling'
import { BlockReceiveWindow, type BlockReceiveAdmission } from './scheduling/receive-window'
import { ContentAdmissions, type ContentAdmission } from './scheduling/admission'
import type { ContentAdmissionOutcome } from './scheduling/capacity-backoff'
import { LaneRequests, type RequestSchedulingObservation } from './scheduling/requests'
import { selectRescue, demandBytes, type ContentLane, type ContentWork } from './scheduling/selection'
import { LaneRescues, rescueDecision, type RescueReason, type DispatchPurpose } from './scheduling/exploration'
import { ContentRaceWon, ContentRaceFailures, raceContent } from './scheduling/race'
import { OperationRetryError, SessionRuntimeError } from '../session/runtime-types'
import type { BlockRecord, FileRevisionDescriptor } from './records'
import type {
  BlockRouteEligibility,
  BlockTransportRoute,
} from './route-policy'

export interface BlockDemand {
  readonly descriptor: FileRevisionDescriptor
  readonly leaseId: Uint8Array
  readonly localBlockIndex: bigint
}

export interface BlockReadObserver {
  received(objectBytes: number): void
  admitted(admission: BlockReceiveAdmission): void
}

export interface BlockLane {
  readonly id: number
  fetchBlock(demand: BlockDemand, signal: AbortSignal, observer?: BlockReadObserver): Promise<BlockRecord>
  close?(): void
}

export class BlockLaneAttemptsError extends AggregateError {
  constructor(errors: readonly unknown[]) {
    super(errors, 'Receiver block attempts exhausted')
    this.name = 'BlockLaneAttemptsError'
  }
}

type LaneState = ContentLane
type FetchedBlock = { state: LaneState; observation: BlockDispatchObservation; record: BlockRecord; timing: BlockDeliveryTiming }

interface BlockDeliveryTiming {
  readonly expectedMilliseconds: number
  readonly elapsedMilliseconds: number
}

export type { ContentWork } from './scheduling/selection'

export interface BlockDispatchObservation {
  readonly dispatchSequence: number
  readonly laneId: number
  readonly laneEpoch: number
  readonly route: BlockTransportRoute
  readonly fileId: string
  readonly localBlockIndex: bigint
}

// Provenance follows the exact authenticated record through cache/singleflight.
// A WeakMap releases it with the bounded broker cache and never retains content.
const deliveredRoutes = new WeakMap<BlockRecord, BlockTransportRoute>()
export function authenticatedBlockRoute(record: BlockRecord): BlockTransportRoute | undefined {
 return deliveredRoutes.get(record)
}

export function inheritAuthenticatedBlockRoute(source: BlockRecord, target: BlockRecord): void {
  const route = deliveredRoutes.get(source)
  if (route !== undefined) deliveredRoutes.set(target, route)
}

export interface BlockRouteObservation extends BlockDispatchObservation {
  readonly usefulBytes: number
}

/** Joined-share authority; protocol generations borrow it instead of resetting evidence order. */
export class BlockDispatchSequenceAuthority {
  #current = 0

  next(): number {
    if (this.#current === Number.MAX_SAFE_INTEGER) {
      throw new RangeError('Block dispatch evidence sequence is exhausted')
    }
    this.#current += 1
    return this.#current
  }
}

export interface BlockSchedulingObservation extends BlockDispatchObservation {
  readonly admission?: BlockReceiveAdmission
  readonly frontier?: import('./scheduling/selection').FrontierOverride
  readonly purpose: DispatchPurpose
  readonly expectedMilliseconds: number
  readonly deliveryEvidence?: import('./scheduling/completion').DeliveryEstimate['evidence']
  readonly rescueReason?: RescueReason
  readonly pendingBytes: number
  readonly bytesPerSecond: number
}

export type BlockRetryObservation = BlockRetryDecision & Readonly<{ fileId: string; localBlockIndex: bigint }>

export interface LaneSetOptions {
  readonly now?: () => number
  readonly onBlockScheduled?: (observation: BlockSchedulingObservation) => void
  readonly onBlockRetry?: (observation: BlockRetryObservation) => void
  readonly onRequestScheduled?: (observation: RequestSchedulingObservation) => void
  readonly dispatchSequence?: BlockDispatchSequenceAuthority
  readonly onBlockDispatched?: (observation: BlockDispatchObservation) => void
  readonly onBlockFetched?: (observation: BlockRouteObservation) => void
  readonly onBlockDelivered?: (observation: BlockRouteObservation, timing: BlockDeliveryTiming) => void
}

interface PendingLane {
  readonly work?: ContentWork
  readonly routes?: BlockRouteEligibility
  readonly resolve: () => void
  readonly reject: (reason: unknown) => void
  readonly signal?: AbortSignal
  abort?: () => void
  unsubscribeRoutes?: () => void
}

export type RemainingWorkObservation = () => { bytes: number; known: boolean }

function attemptOutcome(signal: AbortSignal): SamplingOutcome {
  if (signal.reason instanceof ContentRaceWon) return 'superseded'
  return signal.aborted ? 'cancelled' : 'failed'
}

export class LaneSet {
  readonly #remaining = new Map<RemainingWorkObservation, number>()
  #authenticatedBytes = 0
  #outputBytes = 0
  readonly #lanes = new Map<number, LaneState>()
  readonly #draining = new Map<number, LaneState>()
  readonly #pendingClose = new Set<LaneState>()
  readonly #activeFetches = new Map<LaneState, number>()
  readonly #idleWaiters = new Set<() => void>()
  readonly #work = new Set<Promise<BlockRecord>>()
  readonly #admissionLifetime = new AbortController()
  readonly #waiters = new Set<PendingLane>()
  readonly #dispatchSequence: BlockDispatchSequenceAuthority
  readonly #onBlockDispatched: (observation: BlockDispatchObservation) => void
  readonly #onBlockFetched: NonNullable<LaneSetOptions['onBlockFetched']>
  readonly #onBlockDelivered: LaneSetOptions['onBlockDelivered']
  readonly #now: () => number
  readonly #onBlockScheduled: ((observation: BlockSchedulingObservation) => void) | undefined
  readonly #onBlockRetry: ((observation: BlockRetryObservation) => void) | undefined
  readonly requests: LaneRequests
  readonly #admissions: ContentAdmissions
  readonly #rescues = new LaneRescues()
  readonly #attemptLifetimes = new ContentAttemptLifetimes()
  readonly #lifetime = new AbortController()
  #closed = false

  constructor(options: LaneSetOptions = {}) {
    this.#now = options.now ?? (() => performance.now())
    this.#admissions = new ContentAdmissions(() => [...this.#lanes.values()], this.#now)
    this.requests = new LaneRequests({ now: this.#now, ...(options.onRequestScheduled === undefined ? {} : { observe: options.onRequestScheduled }) })
    this.#onBlockScheduled = options.onBlockScheduled
    this.#onBlockRetry = options.onBlockRetry
    this.#dispatchSequence = options.dispatchSequence ?? new BlockDispatchSequenceAuthority()
    this.#onBlockDispatched = options.onBlockDispatched ?? (() => undefined)
    this.#onBlockFetched = options.onBlockFetched ?? (() => undefined)
    this.#onBlockDelivered = options.onBlockDelivered
  }

  add(lane: BlockLane, route: BlockTransportRoute, laneEpoch = 0): void {
    if (this.#closed) throw new Error('LaneSet is closed')
    if (!Number.isInteger(lane.id) || lane.id <= 0 || this.#lanes.has(lane.id)) {
      throw new TypeError('LaneSet requires a unique positive lane identity')
    }
    if (!Number.isInteger(laneEpoch) || laneEpoch < 0 || laneEpoch > 0xffff_ffff) {
      throw new TypeError('LaneSet requires an unsigned lane epoch')
    }
    const performance = new LanePerformance()
    const receive = new BlockReceiveWindow(this.#now)
    const unsubscribeReceive = receive.subscribeAvailable(() => this.wakeContent())
    this.#lanes.set(lane.id, { lane, laneEpoch, route, inflight: 0, failed: false, performance, sampling: new LaneSampling(), receive, unsubscribeReceive })
    this.requests.add({ id: lane.id, epoch: laneEpoch, route, content: receive })
    this.#wakeWaiters()
  }

  withdraw(laneId: number, laneEpoch: number): void {
    const state = this.#lanes.get(laneId)
    if (state?.laneEpoch !== laneEpoch) return
    state.unsubscribeReceive()
    this.#admissions.removeLane(state)
    this.#lanes.delete(laneId)
    this.#draining.set(laneId, state)
    this.requests.remove(laneId, laneEpoch)
    this.#wakeWaiters()
  }

  remove(laneId: number): void {
    const state = this.#lanes.get(laneId) ?? this.#draining.get(laneId)
    if (state !== undefined) {
      state.unsubscribeReceive()
      this.#admissions.removeLane(state)
      this.#pendingClose.add(state)
      this.#releasePendingClose(state)
    }
    this.#lanes.delete(laneId)
    this.#draining.delete(laneId)
    this.requests.remove(laneId)
    this.#wakeWaiters()
  }

  waitForIdle(): Promise<void> {
    if (this.#work.size === 0) return Promise.resolve()
    return new Promise(resolve => this.#idleWaiters.add(resolve))
  }

  #isActiveLane(state: LaneState): boolean {
    return this.#lanes.get(state.lane.id) === state
  }

  #releasePendingClose(state: LaneState): void {
    if (this.#activeFetches.has(state) || !this.#pendingClose.delete(state)) return
    state.lane.close?.()
  }

  get size(): number {
    return this.#lanes.size
  }

  recordOutput(bytes: number): void { this.#outputBytes += bytes }

  observeRemainingWork(snapshot: RemainingWorkObservation): () => void {
    this.#remaining.set(snapshot, (this.#remaining.get(snapshot) ?? 0) + 1)
    let closed = false
    return () => {
      if (closed) return
      closed = true
      const count = this.#remaining.get(snapshot)! - 1
      if (count === 0) this.#remaining.delete(snapshot)
      else this.#remaining.set(snapshot, count)
    }
  }

  schedulingDemand(): {
    queuedBytes: number; queuedBlocks: number; networkWaitingBytes: number; capacityWaitingBytes: number;
    inFlightBytes: number; unfinishedBytes: number; usefulBytes: number; outputBytes: number;
    remainingBytes: number; remainingKnown: boolean;
  } {
    const demand = this.#admissions.demand()
    // A read waiting for a route has not entered admission yet. Keep it
    // visible for recovery without escalating a bare activation or a sink wait.
    for (const { work } of this.#waiters) {
      if (!work || !work.routes.allows('turn')) continue
      const bytes = demandBytes(work.demand)
      demand.queuedBytes += bytes
      demand.queuedBlocks++
      if (work.capacity?.readiness() === 'consumer') demand.capacityWaitingBytes += bytes
    }
    let inFlightBytes = 0, unfinishedBytes = 0
    for (const lane of this.#lanes.values()) {
      inFlightBytes += lane.performance.pendingBytes
      unfinishedBytes += lane.receive.unfinishedBytes
    }
    let remainingBytes = 0, remainingKnown = this.#remaining.size > 0
    for (const snapshot of this.#remaining.keys()) {
      const work = snapshot()
      remainingBytes += work.bytes
      remainingKnown &&= work.known && Number.isSafeInteger(remainingBytes)
    }
    return { ...demand, inFlightBytes, unfinishedBytes, usefulBytes: this.#authenticatedBytes, outputBytes: this.#outputBytes,
      remainingBytes: this.#remaining.size > 0 ? remainingBytes : demand.queuedBytes + inFlightBytes, remainingKnown }
  }

  laneIds(): readonly number[] {
    return Object.freeze([...this.#lanes.keys()])
  }

  laneEpoch(laneId: number): number | undefined {
    return this.#lanes.get(laneId)?.laneEpoch
  }

  /** True once this exact live lane generation has completed at least one authenticated block read. */
  hasDelivered(laneId: number, laneEpoch: number): boolean {
    const state = this.#lanes.get(laneId)
    return state?.laneEpoch === laneEpoch && state.performance.hasSuccessfulSample
  }

  sampleLane(laneId: number, laneEpoch: number): void {
    const state = this.#lanes.get(laneId)
    if (state === undefined || state.laneEpoch !== laneEpoch) return
    for (const lane of this.#lanes.values()) lane.sampling.stop()
    state.sampling.start(this.#now())
    this.wakeContent()
  }

  stopSampling(laneId: number, laneEpoch: number): void {
    const state = this.#lanes.get(laneId)
    if (state?.laneEpoch === laneEpoch) state.sampling.stop()
  }

  samplingEvidence(laneId: number, laneEpoch: number): SamplingEvidence | undefined {
    const state = this.#lanes.get(laneId)
    return state?.laneEpoch === laneEpoch ? state.sampling.snapshot(this.#now()) : undefined
  }

  eligibleSize(routes: BlockRouteEligibility): number {
    routes.assertActive()
    return this.#availableLanes(routes).length
  }

  eligibleLaneIds(routes: BlockRouteEligibility): readonly number[] {
    routes.assertActive()
    return Object.freeze(this.#availableLanes(routes).map((candidate) => candidate.lane.id))
  }

  isBandwidthWaiting(routes: BlockRouteEligibility): boolean {
    if (this.#closed || this.#admissionLifetime.signal.aborted) return false
    return this.#admissions.isBandwidthWaiting(routes)
  }

  subscribeBandwidthWait(routes: BlockRouteEligibility, listener: (waiting: boolean) => void): () => void {
    let active = true
    let waiting = this.isBandwidthWaiting(routes)
    const publish = () => {
      if (!active) return
      const next = this.isBandwidthWaiting(routes)
      if (next === waiting) return
      waiting = next
      try { listener(next) } catch { /* Bandwidth-wait observation is passive. */ }
    }
    try { listener(waiting) } catch { /* Bandwidth-wait observation is passive. */ }
    if (!active || this.#closed || this.#admissionLifetime.signal.aborted) return () => undefined
    const unsubscribeState = this.#admissions.subscribeState(publish)
    const unsubscribeRoutes = routes.subscribe(publish)
    const onRetire = () => publish()
    this.#admissionLifetime.signal.addEventListener('abort', onRetire, { once: true })
    return () => {
      if (!active) return
      active = false
      unsubscribeState()
      unsubscribeRoutes()
      this.#admissionLifetime.signal.removeEventListener('abort', onRetire)
    }
  }

  waitForContentAdmission(routes: BlockRouteEligibility, signal?: AbortSignal): Promise<void> {
    return this.#waitForContentAvailability(routes, signal)
  }

  async fetch(demand: BlockDemand, routes: BlockRouteEligibility, signal: AbortSignal): Promise<BlockRecord> {
    return this.fetchWork({ demand, routes, signal, priority: 'download', distance: () => 0n })
  }

  wakeContent(): void {
    this.#admissions.wake()
  }

  retire(): void {
    const reason = new SessionRuntimeError('lane', 'Content generation retired')
    this.#admissionLifetime.abort(reason)
    this.requests.close()
    for (const waiter of [...this.#waiters]) this.#rejectWaiter(waiter, reason)
  }

  fetchWork(work: ContentWork): Promise<BlockRecord> {
    const task = withAbortSignals([work.signal, this.#lifetime.signal], signal => this.#fetchWork(work, signal))
    this.#work.add(task)
    const settled = () => {
      this.#work.delete(task)
      if (this.#work.size !== 0) return
      for (const resolve of this.#idleWaiters) resolve()
      this.#idleWaiters.clear()
    }
    task.then(settled, settled)
    return task
  }

  async #fetchWork(work: ContentWork, signal: AbortSignal): Promise<BlockRecord> {
    this.#admissionLifetime.signal.throwIfAborted()
    const { demand, routes } = work
    signal.throwIfAborted()
    routes.assertActive()
    const failures: unknown[] = []
    const attempts = new BlockAttempts(this.#onBlockRetry === undefined ? undefined : decision =>
      this.#onBlockRetry!({ ...decision, fileId: demand.descriptor.fileIdText, localBlockIndex: demand.localBlockIndex }))
    let supplemented = false
    while (true) {
      signal.throwIfAborted()
      routes.assertActive()
      const admission = await this.#admit(work, signal, attempts, failures)
      try {
        const winner = await raceContent(
          signal,
          attemptSignal => this.#fetchAttempt(admission, demand, attemptSignal, attempts, work.onReceive),
          attemptSignal => {
            if (supplemented) return undefined
            const rescue = this.#rescue(work, attempts, admission, attemptSignal)
            supplemented = rescue !== undefined
            return rescue
          },
          isRetryableLaneFailure,
        )
        this.#observeFetched(winner)
        return winner.record
      } catch (error) {
        if (signal.aborted) throw signal.reason ?? error
        failures.push(...retryableLaneFailures(error).filter(failure => !(failure instanceof BandwidthWaitError)))
      }
    }
  }

  #admit(
    work: ContentWork, parent: AbortSignal, attempts: BlockAttempts, failures: readonly unknown[],
  ): Promise<ContentAdmission> {
    return withAbortSignals([parent, this.#admissionLifetime.signal], async signal => {
      signal.throwIfAborted()
      while (!this.#availableLanes(work.routes).some(lane => attempts.allows(lane))) {
        await this.#awaitReplacementOrThrow(failures, attempts, work, signal)
      }
      const admission = await this.#admissions.request(work, signal, lane => attempts.allows(lane))
      if (signal.aborted) { admission.close('cancelled'); throw signal.reason }
      return admission
    })
  }

  #rescue(
    work: ContentWork, attempts: BlockAttempts, primary: ContentAdmission, signal: AbortSignal,
  ): Promise<() => Promise<FetchedBlock>> | undefined {
    if (work.distance() > 0n) return undefined
    work.routes.assertActive()
    const eligible = (lane: ContentLane) => attempts.allows(lane)
    const decide = (lane: ContentLane) => work.distance() > 0n ? undefined
      : rescueDecision(
          { ...primary.permit.progress(), carrierRetired: !this.#isActiveLane(primary.lane) },
          primary.expected,
          lane.receive.estimateCompletion(demandBytes(work.demand)),
        )
    if (!selectRescue([...this.#lanes.values()], work, eligible, decide)) return undefined
    const base = work.capacity
    const rescueWork: ContentWork = { ...work, capacity: {
      lastServed: () => base?.lastServed() ?? 0,
      readiness: () => this.#rescues.available ? base?.readiness() ?? 'ready' : 'network',
      acquire: () => {
        if (!this.#rescues.acquire()) return undefined
        let release: (() => void) | undefined
        try { release = base?.acquire() } catch (error) { this.#rescues.release(); throw error }
        if (base !== undefined && release === undefined) { this.#rescues.release(); return undefined }
        return () => { release?.(); this.#rescues.release() }
      },
    } }
    return this.#admissions.requestRescue(rescueWork, signal, eligible, decide)
      .then(admission => () => this.#fetchAttempt(admission, work.demand, signal, attempts, work.onReceive))
  }

  waitForLeaseIdle(leaseId: Uint8Array): Promise<void> {
    return this.#attemptLifetimes.waitForLeaseIdle(leaseId)
  }

  async #fetchAttempt(
    admission: ContentAdmission,
    demand: BlockDemand,
    signal: AbortSignal,
    attempts: BlockAttempts,
    onReceive?: (objectBytes: number) => void,
  ): Promise<FetchedBlock> {
    const { lane: state, purpose, started, expected, permit, rescueReason, frontier } = admission
    const expectedMilliseconds = expected.milliseconds
    const releaseAttempt = this.#attemptLifetimes.begin(demand.leaseId)
    this.#activeFetches.set(state, (this.#activeFetches.get(state) ?? 0) + 1)
    let outcome: ContentAdmissionOutcome = 'cancelled'
    try {
      signal.throwIfAborted()
      if (!this.#isActiveLane(state)) {
        throw new SessionRuntimeError('lane', 'Content lane is no longer available')
      }
      const observation = Object.freeze({
        dispatchSequence: this.#dispatchSequence.next(),
        laneId: state.lane.id, laneEpoch: state.laneEpoch, route: state.route,
        fileId: demand.descriptor.fileIdText, localBlockIndex: demand.localBlockIndex,
      })
      attempts.started(state, observation.dispatchSequence)
      try {
        this.#onBlockDispatched(observation)
      } catch { /* Diagnostics cannot redirect authenticated work. */ }
      try {
        this.#onBlockScheduled?.(Object.freeze({
          ...observation, purpose, expectedMilliseconds, deliveryEvidence: expected.evidence,
          ...(frontier && { frontier }),
          ...(rescueReason === undefined ? {} : { rescueReason }), admission: permit.admission,
          pendingBytes: state.performance.pendingBytes,
          bytesPerSecond: state.performance.bytesPerSecond,
        }))
      } catch { /* Scheduling observers cannot become transfer authority. */ }
      const record = await state.lane.fetchBlock(demand, signal, {
        received: bytes => { permit.receive(bytes); onReceive?.(bytes) },
        admitted: admission => {
          try {
            this.#onBlockScheduled?.({ ...observation, purpose, expectedMilliseconds, deliveryEvidence: expected.evidence,
              ...(frontier && { frontier }),
              ...(rescueReason === undefined ? {} : { rescueReason }), admission,
              pendingBytes: state.performance.pendingBytes, bytesPerSecond: state.performance.bytesPerSecond })
          } catch { /* Admission evidence cannot redirect content. */ }
        },
      })
      permit.complete()
      outcome = 'completed'
      state.failed = false
      const timing = { expectedMilliseconds, elapsedMilliseconds: Math.max(0, this.#now() - started) }
      return { state, observation, record, timing }
    } catch (error) {
      outcome = attemptOutcome(signal)
      if (!signal.aborted && error instanceof BandwidthWaitError) {
        attempts.waiting(state)
        outcome = error
      } else if (!signal.aborted && error instanceof OperationRetryError) {
        attempts.retryableWindow(state)
        outcome = 'cancelled'
      } else if (!signal.aborted && isRetryableLaneFailure(error)) {
        state.failed = true
        attempts.failed(state)
      }
      throw error
    } finally {
      releaseAttempt()
      admission.close(outcome)
      this.#finishFetch(state)
    }
  }

  #finishFetch(state: LaneState): void {
    const active = this.#activeFetches.get(state)! - 1
    if (active === 0) this.#activeFetches.delete(state)
    else this.#activeFetches.set(state, active)
    this.#releasePendingClose(state)
  }

  #observeFetched({ state, observation, record, timing }: FetchedBlock): void {
    this.#authenticatedBytes += record.data.byteLength
    const delivered = Object.freeze({ ...observation, usefulBytes: record.data.byteLength })
    try {
      this.#onBlockDelivered?.(delivered, timing)
    } catch { /* A trace failure cannot suppress route attribution. */ }
    // A retired route may finish valid content, but cannot attest which replacement path carried it.
    if (!this.#isActiveLane(state)) return
    deliveredRoutes.set(record, state.route)
    try {
      this.#onBlockFetched(delivered)
    } catch {
      // Diagnostics cannot become transfer authority or corrupt an authenticated success.
    }
  }

  close(): void {
    if (this.#closed) return
    this.#closed = true
    this.requests.close()
    this.#lifetime.abort(new Error('LaneSet is closed'))
    for (const state of new Set([...this.#lanes.values(), ...this.#draining.values(), ...this.#pendingClose])) {
      state.unsubscribeReceive()
      this.#admissions.removeLane(state)
      state.lane.close?.()
    }
    this.#lanes.clear()
    this.#draining.clear()
    this.#pendingClose.clear()
    const reason = new Error('LaneSet is closed')
    for (const waiter of [...this.#waiters]) this.#rejectWaiter(waiter, reason)
  }

  #waitForContentAvailability(
    routes: BlockRouteEligibility | undefined,
    signal: AbortSignal | undefined,
    work?: ContentWork,
  ): Promise<void> {
    if (this.#closed) return Promise.reject(new Error('LaneSet is closed'))
    signal?.throwIfAborted()
    routes?.assertActive()
    const available = this.#availableLanes(routes)[0]
    if (available !== undefined) return Promise.resolve()
    return new Promise<void>((resolve, reject) => {
      const waiter: PendingLane = {
        ...(work && { work }),
        ...(routes === undefined ? {} : { routes }),
        resolve,
        reject,
        ...(signal === undefined ? {} : { signal }),
      }
      waiter.abort = () => this.#rejectWaiter(
        waiter,
        signal?.reason ?? new DOMException('Content lane wait aborted', 'AbortError'),
      )
      if (routes !== undefined) {
        waiter.unsubscribeRoutes = routes.subscribe(() => this.#settleWaiter(waiter))
      }
      this.#waiters.add(waiter)
      signal?.addEventListener('abort', waiter.abort, { once: true })
      this.#settleWaiter(waiter)
    })
  }

  #availableLanes(routes?: BlockRouteEligibility): LaneState[] {
    return [...this.#lanes.values()].filter(candidate => routes?.allows(candidate.route) ?? true)
  }

  async #awaitReplacementOrThrow(
    failures: readonly unknown[],
    attempts: BlockAttempts,
    work: ContentWork,
    signal: AbortSignal,
  ): Promise<void> {
    const eligible = this.#availableLanes(work.routes)
    if (!attempts.exhausted && eligible.length === 0) {
      await this.#waitForContentAvailability(work.routes, signal, work)
      return
    }
    if (eligible.some(candidate => attempts.allows(candidate))) return
    if (failures.length === 0) throw new Error('No eligible content lane is available')
    attempts.reportExhausted()
    throw new BlockLaneAttemptsError(failures)
  }

  #wakeWaiters(): void {
    this.wakeContent()
    for (const waiter of [...this.#waiters]) this.#settleWaiter(waiter)
  }

  #settleWaiter(waiter: PendingLane): void {
    if (!this.#waiters.has(waiter)) return
    try {
      waiter.routes?.assertActive()
      const candidate = this.#availableLanes(waiter.routes)[0]
      if (candidate === undefined) return
      this.#finishWaiter(waiter)
      waiter.resolve()
    } catch (error) {
      this.#rejectWaiter(waiter, error)
    }
  }

  #rejectWaiter(waiter: PendingLane, reason: unknown): void {
    if (!this.#waiters.has(waiter)) return
    this.#finishWaiter(waiter)
    waiter.reject(reason)
  }

  #finishWaiter(waiter: PendingLane): void {
    this.#waiters.delete(waiter)
    if (waiter.signal !== undefined && waiter.abort !== undefined) {
      waiter.signal.removeEventListener('abort', waiter.abort)
    }
    waiter.unsubscribeRoutes?.()
  }
}

function retryableLaneFailures(error: unknown): readonly unknown[] {
  if (!(error instanceof ContentRaceFailures)) throw error
  const fatalIndex = error.errors.findIndex((failure: unknown) => !isRetryableLaneFailure(failure))
  if (fatalIndex >= 0) throw error.errors[fatalIndex]
  return error.errors
}

function isRetryableLaneFailure(error: unknown): boolean {
  return error instanceof BandwidthWaitError || error instanceof OperationRetryError ||
    (error instanceof SessionRuntimeError && error.scope === 'lane') ||
    (error instanceof DOMException && error.name === 'AbortError')
}
