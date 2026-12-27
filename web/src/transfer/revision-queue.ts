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
  readonly window: OpenWindow
  readonly depth: number
  readonly ahead: boolean
}

type Retry =
  | { kind: 'confirm' }
  | { kind: 'capacity'; error: RevisionCapacityBusyError; retryAt: number; waitForDemand: boolean }

interface PendingOpen {
  readonly retry: boolean
  readonly admit: (permit: OpenPermit) => void
  readonly cancel: (reason: unknown) => void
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
      for (const pending of this.#pending.splice(0)) pending.cancel(signal.reason)
    }, { once: true })
  }

  async open(fileId: Uint8Array): Promise<RevisionReservation> {
    let retry: Retry | undefined
    let waitedMs = 0
    for (;;) {
      // A refused probe incurs no wait budget until a writer needs it.
      // A refused writer must keep charging even when the window shrinks.
      let permit = retry?.kind === 'capacity' && !retry.waitForDemand
        ? undefined : await this.#reserve(retry !== undefined)
      if (retry?.kind === 'capacity' && retry.retryAt > performance.now()) {
        if (permit) this.#release()
        permit = undefined
        waitedMs += await this.#waitForCapacity(retry, MAX_CAPACITY_WAIT_MS - waitedMs)
      }
      permit ??= await this.#reserve(true)
      let revision: OpenedRevision
      try {
        revision = await this.#open(fileId, permit)
      } catch (error) {
        try { retry = this.#retryFor(error, permit, waitedMs) }
        finally { this.#release() }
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

  #reserve(retry: boolean): Promise<OpenPermit> {
    this.#options.signal.throwIfAborted()
    return new Promise((admit, cancel) => {
      this.#pending.push({ retry, admit, cancel })
      this.#dispatch()
    })
  }

  readonly #release = () => {
    this.#covered -= 1
    this.#dispatch()
  }

  #dispatch(): void {
    if (this.#options.signal.aborted) return
    clearTimeout(this.#demandWake)
    while (this.#pending.length > 0 && this.#covered < this.#window.limit) {
      const ahead = this.#covered >= this.#writers
      const next = this.#pending[0]!
      if (ahead && next.retry) return
      this.#pending.shift()
      this.#covered += 1
      next.admit({ window: this.#window, depth: this.#covered, ahead })
    }
    if (this.#pending.length > 0 && this.#covered < this.#writers && this.#window.probeAfter > 0) {
      // Demand itself was refused. Long-running writers might otherwise
      // leave the queue with no completion to trigger the next probe.
      const delay = Math.max(0, Math.ceil(this.#window.probeAfter - performance.now()))
      this.#demandWake = setTimeout(() => {
        this.#window = { ...this.#window, limit: this.#covered + 1, probeAfter: 0 }
        this.#dispatch()
      }, delay)
    }
  }

  async #open(fileId: Uint8Array, permit: OpenPermit): Promise<OpenedRevision> {
    const { signal, reader } = this.#options
    signal.throwIfAborted()
    this.#opening += 1
    this.stats.peakOpening = Math.max(this.stats.peakOpening, this.#opening)
    if (permit.ahead) this.stats.lookaheadOpens += 1
    try { return await reader.open(fileId, signal) }
    finally { this.#opening -= 1 }
  }

  #retryFor(error: unknown, permit: OpenPermit, waitedMs: number): Retry {
    if (error instanceof RevisionCapacityBusyError) {
      const delay = Math.max(MIN_CAPACITY_RETRY_MS, error.retryAfterMilliseconds)
      const now = performance.now()
      const retryAt = now + delay
      this.#reduceWindow(permit, now, delay)
      if (permit.ahead) this.stats.capacityDeferrals += 1
      else this.stats.demandRefusals += 1
      if (waitedMs >= MAX_CAPACITY_WAIT_MS) throw error
      return { kind: 'capacity', error, retryAt, waitForDemand: permit.ahead }
    }

    // Only an early observation is provisional. A second refusal at actual
    // demand follows the normal file policy, including preserving checkpoints.
    if (!permit.ahead) throw error
    if (isSourceBusyError(error)) this.stats.sourceBusyDeferrals += 1
    else if (isRemoteRevisionUnavailableError(error)) this.stats.unavailableDeferrals += 1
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
    const nextLimit = permit.ahead ? this.#writers : Math.max(1, Math.floor(demand / 2))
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

  async #waitForCapacity(retry: Extract<Retry, { kind: 'capacity' }>, budgetMs: number): Promise<number> {
    // Waiting behind siblings satisfies Retry-After without spending the
    // interruption budget or showing sender pressure while all writers work.
    const remaining = Math.ceil(retry.retryAt - performance.now())
    if (remaining <= 0) return 0
    const delay = Math.min(remaining, budgetMs)
    const { signal, onCapacityWait } = this.#options
    onCapacityWait?.(1, delay, 1)
    try {
      await sleepAbortable(delay, signal)
      if (delay < remaining) throw retry.error
      return delay
    } finally {
      onCapacityWait?.(-1, 0, 0)
    }
  }
}

function sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(signal.reason); return }
    const onAbort = () => { clearTimeout(timer); reject(signal.reason) }
    const timer = setTimeout(() => { signal.removeEventListener('abort', onAbort); resolve() }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}
