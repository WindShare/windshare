import { isRemoteRevisionUnavailableError, isSourceBusyError } from '../content/remote-errors'
import { RevisionCapacityBusyError, type OpenedRevision, type RevisionReader } from '../content/session-services'

const MIN_CAPACITY_RETRY_MS = 100
const MAX_CAPACITY_WAIT_MS = 60_000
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
  readonly waitedMs: number
}

interface CapacityRetry {
  readonly kind: 'capacity'
  readonly error: RevisionCapacityBusyError
  readonly retryAt: number
  waitedMs: number
  wait?: { readonly timer: ReturnType<typeof setTimeout>; readonly exceedsBudget: boolean }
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
    if (retry?.kind === 'capacity' && (retry.retryAt > now || retry.wait?.exceedsBudget)) continue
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
  readonly onCapacityWait?: (deltaWaiting: number, addedWaitMs: number, addedAttempt: number) => void
}

/**
 * Opening, prepared and writing files each cover one future or current writer.
 * The window counts through writer settlement, independently of how early a
 * reader hands its lease to the session's asynchronous retirement queue.
 */
export class RevisionQueue {
  readonly #writers: number
  readonly #maxDepth: number
  readonly #options: RevisionQueueOptions
  readonly #pending: PendingOpen[] = []
  #covered = 0
  #opening = 0
  #window: OpenWindow
  #demandWake: ReturnType<typeof setTimeout> | undefined
  readonly stats = {
    peakOpening: 0, lookaheadOpens: 0, capacityDeferrals: 0, demandRefusals: 0, sourceBusyDeferrals: 0,
    retryPromotions: 0, sourceBusyYields: 0,
    unavailableDeferrals: 0, timeoutDeferrals: 0, lookaheadSuspensions: 0, lookaheadIncreases: 0,
  }

  constructor(writers: number, maxExtra: number, options: RevisionQueueOptions) {
    this.#writers = writers
    this.#maxDepth = writers + maxExtra
    // One probe avoids synchronizing a whole batch on the sender's first refusal.
    this.#window = { limit: Math.min(writers + 1, this.#maxDepth), probeAfter: 0, backoffMs: 0 }
    this.#options = options
    const { signal } = options
    signal.addEventListener('abort', () => {
      clearTimeout(this.#demandWake)
      for (const pending of this.#pending.splice(0)) {
        this.#endWait(pending.retry)
        pending.cancel(signal.reason)
      }
    }, { once: true })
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
      this.#expandWindow(permit)
      return this.#reservation(revision)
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
      this.#options.signal.throwIfAborted()
      const retry = failure && this.#retryFor(failure.error, failure.permit)
      return new Promise<OpenPermit>((admit, cancel) => {
        const pending = { retry, admit, cancel }
        this.#pending.push(pending)
        // A refused writer must keep charging even when the window shrinks.
        if (failure && failure.permit.kind !== 'lookahead') this.#startWait(pending, performance.now())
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
    if (this.#options.signal.aborted) return
    clearTimeout(this.#demandWake)
    while (this.#pending.length > 0) {
      if (this.#covered >= this.#window.limit && !this.#probeDemand()) return
      if (!this.#admitNext()) return
    }
  }

  #probeDemand(): boolean {
    if (this.#covered >= this.#writers || this.#window.probeAfter === 0) return false
    // Long-running writers may leave no completion to trigger a probe.
    // Recheck the deadline on every wake, whichever timer runs first.
    const delay = Math.ceil(this.#window.probeAfter - performance.now())
    if (delay > 0) {
      this.#demandWake = setTimeout(() => this.#dispatch(), delay)
      return false
    }
    this.#window = { ...this.#window, limit: this.#covered + 1, probeAfter: 0 }
    return true
  }

  #admitNext(): boolean {
    const now = performance.now()
    const choice = selectOpen(this.#pending, now)
    const ahead = this.#covered >= this.#writers
    if (!choice) {
      // Queued siblings can absorb Retry-After without charging the wait budget.
      if (!ahead) {
        for (const pending of this.#pending) this.#startWait(pending, now)
      }
      return false
    }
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
    const waitedMs = next.retry?.kind === 'capacity' ? next.retry.waitedMs : 0
    next.admit({ kind, window: this.#window, depth: this.#covered, waitedMs })
    this.#endWait(next.retry)
    return true
  }

  async #open(fileId: Uint8Array, permit: OpenPermit): Promise<OpenedRevision> {
    const { signal, reader } = this.#options
    signal.throwIfAborted()
    this.#opening += 1
    this.stats.peakOpening = Math.max(this.stats.peakOpening, this.#opening)
    if (permit.kind === 'lookahead') this.stats.lookaheadOpens += 1
    try { return await reader.open(fileId, signal) }
    finally { this.#opening -= 1 }
  }

  #retryFor(error: unknown, permit: OpenPermit): Retry {
    if (error instanceof RevisionCapacityBusyError) {
      const delay = Math.max(MIN_CAPACITY_RETRY_MS, error.retryAfterMilliseconds)
      const now = performance.now()
      const retryAt = now + delay
      this.#reduceWindow(permit, now, delay)
      if (permit.kind === 'lookahead') this.stats.capacityDeferrals += 1
      else this.stats.demandRefusals += 1
      if (permit.waitedMs >= MAX_CAPACITY_WAIT_MS) throw error
      return { kind: 'capacity', error, retryAt, waitedMs: permit.waitedMs }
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
    if (limit > this.#writers) this.stats.lookaheadSuspensions += 1
    // A wave of concurrent refusals is one congestion signal. Only a refusal
    // at actual writer demand justifies reducing ordinary parallelism.
    const demand = Math.min(permit.window.limit, this.#writers)
    const nextLimit = permit.kind === 'lookahead' ? this.#writers : Math.max(1, Math.floor(demand / 2))
    const backoff = now < probeAfter ? backoffMs : Math.min(MAX_PROBE_BACKOFF_MS, backoffMs * 2)
    const wait = Math.max(delay, backoff)
    this.#window = { limit: Math.min(limit, nextLimit), probeAfter: Math.max(probeAfter, now + wait), backoffMs: wait }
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
    if (next > this.#writers) this.stats.lookaheadIncreases += 1
    this.#dispatch()
  }

  #startWait(pending: PendingOpen, now: number): void {
    const { retry } = pending
    if (retry?.kind !== 'capacity' || retry.wait || retry.retryAt <= now) return
    // The request remains visible even if a window probe or writer release
    // runs before the timer at the same deadline. It holds no permit.
    const remaining = Math.ceil(retry.retryAt - now)
    const delay = Math.min(remaining, MAX_CAPACITY_WAIT_MS - retry.waitedMs)
    const exceedsBudget = delay < remaining
    retry.waitedMs += delay
    const timer = setTimeout(() => {
      if (retry.wait?.timer !== timer) return
      if (exceedsBudget) {
        this.#pending.splice(this.#pending.indexOf(pending), 1)
        pending.cancel(retry.error)
      }
      this.#endWait(retry)
      this.#dispatch()
    }, delay)
    retry.wait = { timer, exceedsBudget }
    this.#options.onCapacityWait?.(1, delay, 1)
  }

  #endWait(retry: Retry | undefined): void {
    if (retry?.kind !== 'capacity' || !retry.wait) return
    clearTimeout(retry.wait.timer)
    delete retry.wait
    this.#options.onCapacityWait?.(-1, 0, 0)
  }
}
