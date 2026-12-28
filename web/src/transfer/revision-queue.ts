import { isRemoteRevisionUnavailableError, isSourceBusyError } from '../content/remote-errors'
import { RevisionCapacityBusyError, type OpenedRevision, type RevisionReader } from '../content/session-services'
import { SenderCapacityWait } from './sender-capacity'

const MIN_CAPACITY_RETRY_MS = 100
const MAX_PROBE_BACKOFF_MS = 2_000

interface OpenWindow {
  readonly limit: number
  readonly probeAfter: number
  readonly backoffMs: number
}

interface OpenPermit {
  readonly kind: 'lookahead' | 'demand' | 'early-busy-check'
  readonly window: OpenWindow
  readonly depth: number
  readonly probe: CapacityRetry | undefined
}

interface CapacityRetry {
  readonly kind: 'capacity'
  readonly error: RevisionCapacityBusyError
  readonly retryAt: number
}

type Retry =
  | { readonly kind: 'busy' | 'confirm' | 'after-peers' }
  | CapacityRetry

interface PendingOpen {
  readonly retry: Retry | undefined
  readonly admit: (permit: OpenPermit) => void
  readonly cancel: (reason: unknown) => void
}

// The preparation window bounds this scan. Among eligible requests, preserve
// arrival order within each class. A yielded lock waits behind its peers.
function selectOpen(pending: readonly PendingOpen[], now: number) {
  let ordinary: number | undefined
  let hasFresh = false
  for (let index = 0; index < pending.length; index++) {
    const { retry } = pending[index]!
    if (retry?.kind === 'capacity' && retry.retryAt > now) continue
    if (retry && retry.kind !== 'after-peers') return { index, promoted: hasFresh }
    if (!retry) hasFresh = true
    ordinary ??= index
  }
  return ordinary === undefined ? undefined : { index: ordinary, promoted: false }
}

export interface RevisionReservation {
  readonly revision: OpenedRevision
  readonly releaseDemand: () => void
  readonly retire: () => Promise<void>
}

export interface RevisionQueueOptions {
  readonly reader: RevisionReader
  readonly signal: AbortSignal
  readonly capacity?: SenderCapacityWait
}

/**
 * Demand stops at ordinary read capacity. Prepared files and pending commits
 * count through settlement so a slow publication never looks like a sender stall.
 */
export class RevisionQueue {
  readonly #demandLimit: number
  readonly #maxDepth: number
  readonly #reader: RevisionReader
  readonly #lifetime = new AbortController()
  readonly capacity: SenderCapacityWait
  readonly #pending: PendingOpen[] = []
  readonly #probes = new Set<CapacityRetry>()
  #covered = 0
  #opening = 0
  #window: OpenWindow
  #wake: ReturnType<typeof setTimeout> | undefined
  readonly stats = {
    peakOpening: 0, lookaheadOpens: 0, capacityDeferrals: 0, demandRefusals: 0, sourceBusyDeferrals: 0,
    retryPromotions: 0, sourceBusyYields: 0, capacityTimeouts: 0,
    unavailableDeferrals: 0, timeoutDeferrals: 0, lookaheadSuspensions: 0, lookaheadIncreases: 0,
  }

  constructor(options: RevisionQueueOptions & { readonly demandLimit: number; readonly maxDepth: number }) {
    this.#demandLimit = options.demandLimit
    this.#maxDepth = options.maxDepth
    // One probe avoids synchronizing a whole batch on the sender's first refusal.
    this.#window = { limit: Math.min(this.#demandLimit + 1, this.#maxDepth), probeAfter: 0, backoffMs: 0 }
    this.#reader = options.reader
    this.capacity = options.capacity ?? new SenderCapacityWait()
    const { signal } = options
    if (signal.aborted) this.#close(signal.reason)
    else signal.addEventListener('abort', () => this.#close(signal.reason), { once: true })
  }

  #close(reason: unknown): void {
    if (this.#lifetime.signal.aborted) return
    clearTimeout(this.#wake)
    this.#lifetime.abort(reason)
    this.capacity.observeBlockedFiles(0, performance.now())
    for (const pending of this.#pending.splice(0)) pending.cancel(reason)
  }

  async open(fileId: Uint8Array): Promise<RevisionReservation> {
    let admission = this.#reserve()
    for (;;) {
      const permit = await admission
      let revision: OpenedRevision
      try {
        revision = await this.#open(fileId, permit)
      } catch (error) {
        admission = this.#reserve({ error, permit })
        continue
      }
      const reservation = this.#reservation(revision)
      if (permit.probe) this.#dispatch()
      if (this.#lifetime.signal.aborted) {
        await reservation.retire()
        throw this.#lifetime.signal.reason
      }
      this.#expandWindow(permit)
      return reservation
    }
  }

  #reservation(revision: OpenedRevision): RevisionReservation {
    return {
      revision, releaseDemand: this.#release,
      retire: async () => {
        try { await revision.release() } catch { /* Committed bytes are independent of remote cleanup. */ }
      },
    }
  }

  #reserve(failure?: { error: unknown; permit: OpenPermit }): Promise<OpenPermit> {
    if (failure) this.#covered -= 1
    try {
      this.#lifetime.signal.throwIfAborted()
      const retry = failure && this.#retryFor(failure.error, failure.permit)
      return new Promise<OpenPermit>((admit, cancel) => {
        this.#pending.push({ retry, admit, cancel })
      })
    } finally {
      // A failed permit and its replacement are one scheduling decision.
      // Terminal errors also release the next file.
      this.#dispatch()
    }
  }

  readonly #release = () => {
    this.#covered -= 1
    this.#dispatch()
  }

  #dispatch(): void {
    if (this.#lifetime.signal.aborted) return
    clearTimeout(this.#wake)
    const now = performance.now()
    const blocked = this.#blockingRefusal()
    this.capacity.observeBlockedFiles(blocked ? this.#pending.length + this.#probes.size : 0, now)
    if (this.#lifetime.signal.aborted) return
    const wakeAt = blocked ? this.#probeCapacity(blocked, now) : this.#fillWindow(now)
    if (wakeAt < Infinity) this.#wake = setTimeout(() => this.#dispatch(), Math.ceil(wakeAt - performance.now()))
  }

  #blockingRefusal(): CapacityRetry | undefined {
    // A prepared or writing file can still make progress, even during a slow
    // read or commit. A retry in flight is still waiting for proof of capacity.
    if (this.#covered !== this.#probes.size) return
    let refusal = this.#probes.values().next().value
    for (const { retry } of this.#pending) {
      if (retry?.kind !== 'capacity') return
      refusal = retry
    }
    return refusal
  }

  #expireIfDue(refusal: CapacityRetry, now: number): boolean {
    if (now < this.capacity.deadline) return false
    this.stats.capacityTimeouts += 1
    this.#close(refusal.error)
    return true
  }

  #probeCapacity(refusal: CapacityRetry, now: number): number {
    if (this.#expireIfDue(refusal, now)) return Infinity
    const deadline = this.capacity.deadline
    // All work shares this bottleneck. Keep one probe in flight and keep its
    // response time inside the same deadline, including on serial outputs.
    if (this.#probes.size > 0) return deadline
    // A recent lookahead refusal must not postpone the first real demand.
    // Only repeated refusals during this stall justify spacing out all probes.
    const next = Math.max(this.#earliestRetry(), this.capacity.probed ? this.#window.probeAfter : 0)
    if (now < next) return Math.min(next, deadline)
    this.#admitNext(now)
    return deadline
  }

  #earliestRetry(): number {
    let next = Infinity
    for (const { retry } of this.#pending) {
      if (retry?.kind === 'capacity') next = Math.min(next, retry.retryAt)
    }
    return next
  }

  #fillWindow(now: number): number {
    while (this.#pending.length > 0) {
      if (this.#covered >= this.#window.limit) {
        const { probeAfter } = this.#window
        if (this.#covered >= this.#demandLimit || probeAfter === 0) return Infinity
        if (now < probeAfter) return probeAfter
        this.#window = { ...this.#window, limit: this.#covered + 1, probeAfter: 0 }
      }
      if (!this.#admitNext(now)) return this.#covered >= this.#demandLimit ? Infinity : this.#earliestRetry()
    }
    return Infinity
  }

  #admitNext(now: number): boolean {
    const choice = selectOpen(this.#pending, now)
    const ahead = this.#covered >= this.#demandLimit
    if (!choice) return false
    const { index, promoted } = choice
    const next = this.#pending[index]!
    if (ahead && next.retry) return false
    this.#pending.splice(index, 1)
    let kind: OpenPermit['kind'] = ahead ? 'lookahead' : 'demand'
    if (promoted) {
      this.stats.retryPromotions += 1
      if (next.retry?.kind === 'busy') kind = 'early-busy-check'
    }
    this.#covered += 1
    const probe = next.retry?.kind === 'capacity' ? next.retry : undefined
    if (probe) this.#probes.add(probe)
    next.admit({ kind, window: this.#window, depth: this.#covered, probe })
    return true
  }

  async #open(fileId: Uint8Array, permit: OpenPermit): Promise<OpenedRevision> {
    const { signal } = this.#lifetime
    if (permit.probe) this.capacity.recordProbe(performance.now())
    signal.throwIfAborted()
    this.#opening += 1
    this.stats.peakOpening = Math.max(this.stats.peakOpening, this.#opening)
    if (permit.kind === 'lookahead') this.stats.lookaheadOpens += 1
    try { return await this.#reader.open(fileId, signal) }
    finally {
      this.#opening -= 1
      if (permit.probe) {
        // A background tab may deliver the response before an overdue timer.
        this.#expireIfDue(permit.probe, performance.now())
        this.#probes.delete(permit.probe)
      }
    }
  }

  #retryFor(error: unknown, permit: OpenPermit): Retry {
    if (error instanceof RevisionCapacityBusyError) {
      const delay = Math.max(MIN_CAPACITY_RETRY_MS, error.retryAfterMilliseconds)
      const now = performance.now()
      const retryAt = now + delay
      this.#reduceWindow(permit, now, delay)
      if (permit.kind === 'lookahead') this.stats.capacityDeferrals += 1
      else this.stats.demandRefusals += 1
      return { kind: 'capacity', error, retryAt }
    }

    // Advancing a busy check past queued siblings can catch the same lock.
    // Yield to those siblings once without spending the ordinary confirmation.
    if (permit.kind === 'early-busy-check' && isSourceBusyError(error)) {
      this.stats.sourceBusyYields += 1
      return { kind: 'after-peers' }
    }
    if (permit.kind !== 'lookahead') throw error
    if (isSourceBusyError(error)) {
      this.stats.sourceBusyDeferrals += 1
      return { kind: 'busy' }
    }
    if (isRemoteRevisionUnavailableError(error)) this.stats.unavailableDeferrals += 1
    else if (error instanceof DOMException && error.name === 'TimeoutError') this.stats.timeoutDeferrals += 1
    else throw error
    return { kind: 'confirm' }
  }

  #reduceWindow(permit: OpenPermit, now: number, delay: number): void {
    const { limit, probeAfter, backoffMs } = this.#window
    if (limit > this.#demandLimit) this.stats.lookaheadSuspensions += 1
    // A wave of concurrent refusals is one congestion signal. Only a refusal
    // at ordinary read demand justifies reducing parallelism.
    const demand = Math.min(permit.window.limit, this.#demandLimit)
    const nextLimit = permit.kind === 'lookahead' ? this.#demandLimit : Math.max(1, Math.floor(demand / 2))
    const backoff = now < probeAfter ? backoffMs : Math.min(MAX_PROBE_BACKOFF_MS, backoffMs * 2)
    const wait = Math.max(delay, backoff)
    const nextProbe = this.capacity.scheduleProbe(now, delay, wait)
    this.#window = { limit: Math.min(limit, nextLimit), probeAfter: Math.max(probeAfter, nextProbe), backoffMs: wait }
  }

  #expandWindow(permit: OpenPermit): void {
    const { limit, probeAfter, backoffMs } = this.#window
    // Late successes from before a refusal cannot reopen the window.
    if (permit.window !== this.#window || permit.depth !== limit) return
    if (performance.now() < probeAfter) return
    if (limit === this.#maxDepth) {
      // Reaching the ceiling is only a proposal until that probe succeeds.
      if (backoffMs > 0) this.#window = { limit, probeAfter: 0, backoffMs: 0 }
      return
    }
    const next = limit + 1
    this.#window = { limit: next, probeAfter: 0, backoffMs }
    if (next > this.#demandLimit) this.stats.lookaheadIncreases += 1
    this.#dispatch()
  }
}
