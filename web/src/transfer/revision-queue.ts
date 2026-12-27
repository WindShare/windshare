import { isRemoteRevisionUnavailableError, isSourceBusyError } from '../content/remote-errors'
import { RevisionCapacityBusyError, type OpenedRevision, type RevisionReader } from '../content/session-services'

const MIN_CAPACITY_RETRY_MS = 100
const MAX_CAPACITY_WAIT_MS = 60_000

type OpenMode = 'needed' | { readonly extraLeases: number }
type Retry =
  | { kind: 'confirm' }
  | { kind: 'capacity'; error: RevisionCapacityBusyError; retryAt: number }

interface PendingOpen {
  readonly retry: boolean
  readonly admit: (mode: OpenMode) => void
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
 * A rejected lookahead rejoins as required work. Fresh speculation cannot bypass
 * it, but an already prepared file must still be able to use a free writer.
 */
export class RevisionQueue {
  readonly #writers: number
  readonly #maxExtra: number
  readonly #options: RevisionQueueOptions
  readonly #pending: PendingOpen[] = []
  #covered = 0
  #leaseClaims = 0
  #opening = 0
  #extraLimit: number
  #probeAfter = 0
  readonly stats = {
    peakOpening: 0, lookaheadOpens: 0, capacityDeferrals: 0, sourceBusyDeferrals: 0,
    unavailableDeferrals: 0, timeoutDeferrals: 0, lookaheadSuspensions: 0, lookaheadIncreases: 0,
  }

  constructor(writers: number, maxExtra: number, options: RevisionQueueOptions) {
    this.#writers = writers
    this.#maxExtra = maxExtra
    // One probe avoids synchronizing a whole batch on the sender's first refusal.
    this.#extraLimit = Math.min(1, maxExtra)
    this.#options = options
    const { signal } = options
    signal.addEventListener('abort', () => {
      for (const pending of this.#pending.splice(0)) pending.cancel(signal.reason)
    }, { once: true })
  }

  async open(fileId: Uint8Array): Promise<RevisionReservation> {
    let retry: Retry | undefined
    let waitedMs = 0
    for (;;) {
      const mode = await this.#reserve(retry !== undefined)
      let revision: OpenedRevision | undefined
      try {
        if (retry?.kind === 'capacity') {
          waitedMs += await this.#waitForCapacity(retry, MAX_CAPACITY_WAIT_MS - waitedMs)
        }
        try {
          revision = await this.#open(fileId, mode)
        } catch (error) {
          retry = this.#retryFor(error, mode, waitedMs)
          continue
        }
        this.#expandLookahead(mode)
        return this.#reservation(revision)
      } finally {
        if (revision === undefined) {
          this.#leaseClaims -= 1
          this.#release()
        }
      }
    }
  }

  #reservation(revision: OpenedRevision): RevisionReservation {
    return { revision, releaseDemand: this.#release, retire: () => this.#retire(revision) }
  }

  #reserve(retry: boolean): Promise<OpenMode> {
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

  async #retire(revision: OpenedRevision): Promise<void> {
    try { await revision.release() } catch { /* Committed bytes are independent of remote cleanup. */ }
    this.#leaseClaims -= 1
    this.#dispatch()
  }

  #dispatch(): void {
    if (this.#options.signal.aborted) return
    while (this.#pending.length > 0) {
      const ahead = this.#covered >= this.#writers
      const next = this.#pending[0]!
      // A closing writer still covers demand but its lease can already be
      // reused, even when the sender cannot afford an extra open.
      if (ahead && (next.retry || this.#leaseClaims >= this.#writers + this.#extraLimit)) return
      this.#pending.shift()
      this.#covered += 1
      this.#leaseClaims += 1
      next.admit(ahead ? { extraLeases: Math.max(0, this.#leaseClaims - this.#writers) } : 'needed')
    }
  }

  async #open(fileId: Uint8Array, mode: OpenMode): Promise<OpenedRevision> {
    const { signal, reader } = this.#options
    signal.throwIfAborted()
    this.#opening += 1
    this.stats.peakOpening = Math.max(this.stats.peakOpening, this.#opening)
    if (mode !== 'needed') this.stats.lookaheadOpens += 1
    try { return await reader.open(fileId, signal) }
    finally { this.#opening -= 1 }
  }

  #retryFor(error: unknown, mode: OpenMode, waitedMs: number): Retry {
    if (error instanceof RevisionCapacityBusyError) {
      const delay = Math.max(MIN_CAPACITY_RETRY_MS, error.retryAfterMilliseconds)
      const retryAt = performance.now() + delay
      if (this.#extraLimit > 0) this.stats.lookaheadSuspensions += 1
      this.#extraLimit = 0
      this.#probeAfter = Math.max(this.#probeAfter, retryAt)
      if (waitedMs >= MAX_CAPACITY_WAIT_MS) throw error
      if (mode !== 'needed') this.stats.capacityDeferrals += 1
      return { kind: 'capacity', error, retryAt }
    }

    // Only an early observation is provisional. A second refusal at actual
    // demand follows the normal file policy, including preserving checkpoints.
    if (mode === 'needed') throw error
    if (isSourceBusyError(error)) this.stats.sourceBusyDeferrals += 1
    else if (isRemoteRevisionUnavailableError(error)) this.stats.unavailableDeferrals += 1
    else if (error instanceof DOMException && error.name === 'TimeoutError') this.stats.timeoutDeferrals += 1
    else throw error
    return { kind: 'confirm' }
  }

  #expandLookahead(mode: OpenMode): void {
    // Several opens at the same concurrency only prove that level once.
    // A replacement during commit alone cannot justify further expansion.
    if (this.#extraLimit >= this.#maxExtra || performance.now() < this.#probeAfter) return
    if (this.#extraLimit > 0 && (mode === 'needed' || mode.extraLeases !== this.#extraLimit)) return
    this.#extraLimit += 1
    this.stats.lookaheadIncreases += 1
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
