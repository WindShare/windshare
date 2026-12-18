import {
  relayCandidates, type RelayCandidateSource, type RelayCandidates, type RelayExpansionOptions,
} from './candidates'
import { firstUsableRelay, RelayEndpointFailure } from './race'
import { systemReconnectClock, type ReconnectClock } from '../recovery-clock'
import {
  earliestRecoveryRetry, isRelayRejection, isShareRecoveryFailure, isShareWide, isTerminalRecoveryFailure,
  latestRecoveryRetry, recoveryDisposition, recoveryRetry, RelayCooldownError, RelayDiscoveryPendingError, type RecoveryRetry,
} from '../recovery-failure'

export interface RelayWaitContext {
  readonly relayReport?: 'partial-stop'
}

// A stop carries no remaining lifetime. Limit routine probes during an outage
// to one per ten minutes, and always refresh skipped reports before giving up.
const STOP_PROBE_INTERVAL_MS = 10 * 60 * 1_000

type EndpointRejection =
  | { readonly kind: 'terminal'; readonly failure: RelayEndpointFailure }
  | { readonly kind: 'stopped'; readonly failure: RelayEndpointFailure; readonly probeAt: number }
  | { readonly kind: 'parked'; readonly failure: RelayEndpointFailure; readonly probeAt: number }
  | { readonly kind: 'cooldown'; readonly failure: RelayEndpointFailure; readonly retry: RecoveryRetry }

/** One share owns relay eligibility from the first dial through later generations. */
export class RelayRecovery {
  readonly candidates: RelayCandidates
  readonly #clock: Pick<ReconnectClock, 'now'>
  readonly #rejections = new Map<string, EndpointRejection>()

  constructor(source: RelayCandidateSource, clock: Pick<ReconnectClock, 'now'> = systemReconnectClock) {
    this.candidates = relayCandidates(source)
    this.#clock = clock
  }

  async race<T>(
    signal: AbortSignal,
    connect: (base: string, signal: AbortSignal) => Promise<T>,
    close: (value: T) => Promise<void>,
    expansion?: RelayExpansionOptions,
  ): Promise<T> {
    for (const [base, rejection] of this.#rejections) {
      if (rejection.kind === 'parked') this.#rejections.delete(base)
    }
    const skipped = new Set<string>()
    const dial = (base: string, candidateSignal: AbortSignal) =>
      this.#attempt(base, candidateSignal, () => connect(base, candidateSignal))
    const eligible = (base: string) => {
      const rejection = this.#blockingRejection(base, this.#clock.now())
      if (rejection?.kind === 'stopped') skipped.add(base)
      else skipped.delete(base)
      return rejection === undefined
    }
    try {
      const value = await firstUsableRelay(this.candidates, signal, dial, close, {
        fatal: isShareRecoveryFailure, eligible,
        ...(expansion === undefined ? {} : { expansion }),
      }).catch((failure: unknown) => {
        signal.throwIfAborted()
        if (isShareRecoveryFailure(failure) || !this.#needsConfirmation(skipped)) throw failure
        for (const base of skipped) this.#rejections.delete(base)
        return firstUsableRelay([...skipped], signal, dial, close, { fatal: isShareRecoveryFailure })
      })
      this.#connected()
      return value
    } catch (failure) {
      signal.throwIfAborted()
      throw this.#selectionFailure(failure)
    }
  }

  #needsConfirmation(skipped: ReadonlySet<string>): boolean {
    return skipped.size > 0 && this.candidates.complete && this.candidates.bases.every(base =>
      skipped.has(base) || this.#rejections.get(base)?.kind === 'stopped')
  }

  /** Attaching a secondary lane must respect the current session's parked routes. */
  async attach<T>(base: string, signal: AbortSignal, connect: () => Promise<T>): Promise<T> {
    const value = await this.#attempt(base, signal, connect)
    if (!signal.aborted) this.#connected()
    return value
  }

  #connected(): void {
    // A usable session invalidates historical stop evidence. Keep the failed
    // routes parked for secondary attaches until the next fresh session race.
    for (const [base, hint] of this.#rejections) {
      if (hint.kind === 'stopped') this.#rejections.set(base, { ...hint, kind: 'parked' })
    }
  }

  async #attempt<T>(base: string, signal: AbortSignal, connect: () => Promise<T>): Promise<T> {
    signal.throwIfAborted()
    const rejection = this.#blockingRejection(base, this.#clock.now())
    if (rejection?.kind === 'cooldown') throw new RelayCooldownError(rejection.retry, rejection.failure.cause)
    if (rejection !== undefined) throw rejection.failure.cause
    try {
      return await connect()
    } catch (failure) {
      if (!signal.aborted) this.recordFailure(base, failure)
      throw failure
    }
  }

  recordFailure(base: string, cause: unknown): void {
    const now = this.#clock.now()
    const previous = this.#blockingRejection(base, now)
    if (previous !== undefined && previous.kind !== 'cooldown') return
    const reason = recoveryDisposition(cause)
    if (isRelayRejection(reason)) {
      const failure = new RelayEndpointFailure(base, cause)
      this.#rejections.set(base, reason === 'relay-stopped'
        ? { kind: 'stopped', failure, probeAt: now + STOP_PROBE_INTERVAL_MS }
        : { kind: 'terminal', failure })
      return
    }
    if (isShareWide(reason)) return
    const retry = recoveryRetry(cause, now)
    if (retry !== undefined && latestRecoveryRetry(previous?.retry, retry) === retry) {
      this.#rejections.set(base, { kind: 'cooldown', failure: new RelayEndpointFailure(base, cause), retry })
    }
  }

  get waitContext(): RelayWaitContext {
    const now = this.#clock.now()
    for (const rejection of this.#rejections.values()) {
      if (rejection.kind === 'stopped' && rejection.probeAt > now) {
        return { relayReport: 'partial-stop' }
      }
    }
    return {}
  }

  nextRetry(): RecoveryRetry | undefined {
    // Incomplete discovery can still supply a route that has never been attempted.
    if (this.candidates.expanding || !this.candidates.complete) return undefined
    const now = this.#clock.now()
    let earliest: RecoveryRetry | undefined
    for (const base of this.candidates.bases) {
      const rejection = this.#blockingRejection(base, now)
      if (rejection === undefined || rejection.kind === 'parked') return undefined
      if (rejection.kind === 'cooldown') earliest = earliestRecoveryRetry(earliest, rejection.retry)
    }
    return earliest
  }

  #selectionFailure(failure: unknown): unknown {
    if (isShareRecoveryFailure(failure)) return failure
    const rejections = this.candidates.bases.map(base => this.#rejections.get(base))
    if (this.candidates.complete && rejections.length > 0 && rejections.every(
      rejection => rejection?.kind === 'terminal' || rejection?.kind === 'stopped',
    )) {
      if (rejections.length === 1) return rejections[0]!.failure
      return new AggregateError(rejections.map(rejection => rejection.failure),
        'All relay endpoints rejected this share', { cause: failure })
    }
    const cooldowns = rejections.filter(rejection => rejection?.kind === 'cooldown')
    // A race with every candidate skipped has no dial errors. Its empty
    // aggregate must not mask the known transport interruption.
    const noDials = failure instanceof AggregateError && failure.errors.length === 0
    if (cooldowns.length > 0 && (noDials || isTerminalRecoveryFailure(failure))) {
      const waiting = cooldowns.map(rejection => rejection.failure)
      return new AggregateError(noDials ? waiting : [failure, ...waiting],
        'Some relay endpoints are cooling down', { cause: failure })
    }
    if (!this.candidates.complete) return this.#incompleteSelectionFailure(failure, noDials)
    return failure
  }

  #incompleteSelectionFailure(failure: unknown, noDials: boolean): unknown {
    if (!noDials && this.candidates.bases.length && !isTerminalRecoveryFailure(failure)) return failure
    // Missing directory results or transient refresh errors leave unresolved
    // aliases open; terminal rejections on known endpoints cannot end the share.
    const unresolved = new RelayDiscoveryPendingError(this.candidates.expansionFailure)
    return noDials || !this.candidates.bases.length ? unresolved
      : new AggregateError([failure, unresolved], unresolved.message, { cause: failure })
  }

  #blockingRejection(base: string, now: number): EndpointRejection | undefined {
    const rejection = this.#rejections.get(base)
    if ((rejection?.kind === 'stopped' || rejection?.kind === 'parked') && rejection.probeAt <= now ||
        rejection?.kind === 'cooldown' && rejection.retry.retryAt <= now) {
      this.#rejections.delete(base)
      return undefined
    }
    return rejection
  }
}
