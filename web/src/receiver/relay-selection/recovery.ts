import {
  relayCandidates, type RelayCandidateSource, type RelayCandidates,
} from './candidates'
import { firstUsableRelay, RelayEndpointFailure } from './race'
import type { ProtocolTraceSource, RelayEligibilityTraceEvent, RelaySelectionTrace } from '../../session/diagnostics'
import type { RecoverySchedule } from '../recovery-wait'
import { systemReconnectClock, type ReconnectClock } from '../recovery-clock'
import {
  AllRelaysStoppedError, earliestRecoveryRetry, isShareRecoveryFailure, isTerminalRecoveryFailure,
  latestRecoveryRetry, recoveryDecision, recoveryRetry, RelayCooldownError, RelayDiscoveryPendingError, type RecoveryRetry,
} from '../recovery-failure'

export type ReconnectIntent = 'automatic' | 'retry'
export type RelayAttemptIntent = ReconnectIntent | 'continue'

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

/** Manual rechecks can release a cached stop. Connection-wide deadlines
 * still constrain every route, including a manually rechecked one. */
export function relayRetrySchedule(
  recovery: Pick<RelayRecovery, 'nextRetry'> | undefined, error: unknown, now: number,
): RecoverySchedule {
  const global = error instanceof RelayCooldownError && recovery !== undefined ? undefined : recoveryRetry(error, now)
  return {
    automatic: latestRecoveryRetry(global, recovery?.nextRetry('automatic')),
    manual: latestRecoveryRetry(global, recovery?.nextRetry('retry')),
  }
}

interface RelayRecoveryTrace {
  readonly source: ProtocolTraceSource | undefined
  readonly shareId: string
}

/** One share owns relay eligibility from the first dial through later generations. */
export class RelayRecovery {
  readonly candidates: RelayCandidates
  readonly #clock: Pick<ReconnectClock, 'now'>
  readonly #rejections = new Map<string, EndpointRejection>()
  readonly #trace: RelayRecoveryTrace | undefined
  #round = 0
  #selection: RelaySelectionTrace | undefined

  get selection(): RelaySelectionTrace | undefined { return this.#selection }

  constructor(source: RelayCandidateSource, clock: Pick<ReconnectClock, 'now'> = systemReconnectClock, trace?: RelayRecoveryTrace) {
    this.candidates = relayCandidates(source)
    this.#clock = clock
    this.#trace = trace
  }

  #traceEligibility(
    failure: RelayEndpointFailure, transition: RelayEligibilityTraceEvent['transition'],
    delayMilliseconds?: number, waitReason?: RelayEligibilityTraceEvent['waitReason'],
  ): void {
    try {
      this.#trace?.source?.current?.({
        eventName: 'relay_eligibility', correlation: {}, shareId: this.#trace.shareId,
        relayIdentity: failure.relayIdentity, latestRound: this.#round, transition,
        ...(delayMilliseconds === undefined ? {} : { delayMilliseconds }),
        ...(waitReason === undefined ? {} : { waitReason }),
      })
    } catch {
      // A diagnostic observer must never prevent a retry or release a cooldown.
    }
  }

  async race<T>(
    signal: AbortSignal,
    connect: (base: string, signal: AbortSignal) => Promise<T>,
    close: (value: T) => Promise<void>,
    intent: RelayAttemptIntent = 'automatic',
  ): Promise<T> {
    const round = ++this.#round
    this.#selection = undefined
    const pendingRechecks = this.#prepareRoutes(intent)
    let rechecked = pendingRechecks?.size ?? 0
    // The shared cache controls eligibility. Only this race's observations
    // can establish coverage, even if a secondary attach finishes mid-dial.
    const reports = new Map<string, EndpointRejection>()
    const skipped = new Set<string>()
    const observe = (outcome: string) => {
      if (this.#round !== round) return
      const replies = [...reports.values()]
      const expansion = this.candidates.expansionFailure === undefined ? 'incomplete' : 'failed'
      this.#selection = {
        round, intent, candidates: this.candidates.bases.length, complete: this.candidates.complete,
        ...(!this.candidates.complete && { discovery: this.candidates.expanding ? 'pending' : expansion }),
        stopped: replies.filter(r => r.kind === 'stopped').length,
        cooling: replies.filter(r => r.kind === 'cooldown').length,
        skipped: skipped.size, rechecked, outcome,
      }
    }
    const dial = async (base: string, candidateSignal: AbortSignal) => {
      try {
        return await connect(base, candidateSignal)
      } catch (cause) {
        if (!candidateSignal.aborted) {
          pendingRechecks?.delete(base)
          const report = this.#recordFailure(base, cause)
          if (report !== undefined) reports.set(base, report)
        }
        throw cause
      }
    }
    const eligible = (base: string) => {
      const rejection = this.#blockingRejection(base, this.#clock.now())
      // Expansion may revisit a previously blocked candidate.
      skipped.delete(base)
      reports.delete(base)
      if (rejection?.kind === 'stopped') skipped.add(base)
      else if (rejection !== undefined) reports.set(base, rejection)
      return rejection === undefined
    }
    try {
      const value = await firstUsableRelay(this.candidates, signal, dial, close, {
        fatal: isShareRecoveryFailure, eligible,
        expansion: { explicit: intent !== 'automatic' },
      }).catch((failure: unknown) => {
        signal.throwIfAborted()
        if (isShareRecoveryFailure(failure) || !this.#needsConfirmation(skipped, reports)) throw failure
        rechecked += skipped.size
        for (const base of skipped) {
          const hint = this.#rejections.get(base)
          if (hint?.kind === 'stopped') {
            this.#rejections.delete(base)
            this.#traceEligibility(hint.failure, 'stop_recheck')
          }
        }
        return firstUsableRelay([...skipped], signal, dial, close, { fatal: isShareRecoveryFailure, eligible })
      })
      observe('connected')
      this.#connected()
      return value
    } catch (failure) {
      if (signal.aborted && pendingRechecks) this.#restoreUnansweredStops(round, pendingRechecks)
      signal.throwIfAborted()
      const result = this.#selectionFailure(failure, reports)
      const decision = recoveryDecision(result)
      observe(decision.kind === 'ended' ? decision.evidence : decision.kind)
      throw result
    }
  }

  #prepareRoutes(intent: RelayAttemptIntent): Map<string, EndpointRejection> | undefined {
    let rechecks: Map<string, EndpointRejection> | undefined
    for (const [base, hint] of this.#rejections) {
      if (intent === 'retry' && hint.kind === 'stopped') {
        rechecks ??= new Map()
        rechecks.set(base, hint)
      } else if (hint.kind !== 'parked') continue
      this.#rejections.delete(base)
      if (hint.kind === 'stopped') this.#traceEligibility(hint.failure, 'stop_manual_retry')
    }
    return rechecks
  }

  #restoreUnansweredStops(round: number, rechecks: ReadonlyMap<string, EndpointRejection>): void {
    // A cancelled probe learned nothing. Keep its original suppression deadline
    // without overwriting a newer report or counting it as a fresh reply.
    if (round !== this.#round) return
    for (const [base, hint] of rechecks) {
      if (!this.#rejections.has(base)) {
        this.#rejections.set(base, hint)
        this.#traceEligibility(hint.failure, 'stop_restored')
      }
    }
  }

  #needsConfirmation(skipped: ReadonlySet<string>, reports: ReadonlyMap<string, EndpointRejection>): boolean {
    // A cached receipt may have expired even when the remaining routes denied access.
    return skipped.size > 0 && this.candidates.complete && this.candidates.bases.every(base => {
      const kind = reports.get(base)?.kind
      return skipped.has(base) || kind === 'stopped' || kind === 'terminal'
    })
  }

  /** Attaching a secondary lane must respect the current session's parked routes. */
  async attach<T>(base: string, signal: AbortSignal, connect: () => Promise<T>): Promise<T> {
    signal.throwIfAborted()
    const rejection = this.#blockingRejection(base, this.#clock.now())
    if (rejection?.kind === 'cooldown') throw new RelayCooldownError(rejection.retry, rejection.failure.cause)
    if (rejection !== undefined) throw rejection.failure.cause
    try {
      const value = await connect()
      if (!signal.aborted) this.#connected()
      return value
    } catch (failure) {
      if (!signal.aborted) this.recordFailure(base, failure)
      throw failure
    }
  }

  #connected(): void {
    // A usable session invalidates historical stop evidence. Keep the failed
    // routes parked for secondary attaches until the next fresh session race.
    for (const [base, hint] of this.#rejections) {
      if (hint.kind !== 'stopped') continue
      this.#rejections.set(base, { ...hint, kind: 'parked' })
      this.#traceEligibility(hint.failure, 'stop_cleared_on_connect')
    }
  }

  recordFailure(base: string, cause: unknown): void {
    this.#recordFailure(base, cause)
  }

  #recordFailure(base: string, cause: unknown): EndpointRejection | undefined {
    const now = this.#clock.now()
    const previous = this.#blockingRejection(base, now)
    if (previous !== undefined && previous.kind !== 'cooldown') return undefined
    const decision = recoveryDecision(cause)
    if (decision.kind === 'refused' || decision.kind === 'invalid-data') {
      const failure = new RelayEndpointFailure(base, cause)
      const report: EndpointRejection = decision.kind === 'refused' && decision.reason === 'relay-stopped'
        ? { kind: 'stopped', failure, probeAt: now + STOP_PROBE_INTERVAL_MS }
        : { kind: 'terminal', failure }
      this.#rejections.set(base, report)
      if (report.kind === 'stopped') this.#traceEligibility(failure, 'stop_cached', STOP_PROBE_INTERVAL_MS)
      return report
    }
    if (decision.kind === 'ended' || decision.kind === 'session-failed') return undefined
    const retry = recoveryRetry(cause, now)
    if (retry === undefined || latestRecoveryRetry(previous?.retry, retry) !== retry) return previous
    const report: EndpointRejection = { kind: 'cooldown', failure: new RelayEndpointFailure(base, cause), retry }
    this.#rejections.set(base, report)
    this.#traceEligibility(report.failure, 'cooldown', retry.retryAt - now, retry.reason)
    return report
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

  nextRetry(intent: ReconnectIntent = 'automatic'): RecoveryRetry | undefined {
    // Incomplete discovery can still supply a route that has never been attempted.
    if (this.candidates.expanding || !this.candidates.complete) return undefined
    const now = this.#clock.now()
    let earliest: RecoveryRetry | undefined
    for (const base of this.candidates.bases) {
      const rejection = this.#blockingRejection(base, now)
      if (rejection === undefined || rejection.kind === 'parked') return undefined
      if (intent === 'retry' && rejection.kind === 'stopped') return undefined
      if (rejection.kind === 'cooldown') earliest = earliestRecoveryRetry(earliest, rejection.retry)
    }
    return earliest
  }

  #selectionFailure(failure: unknown, observations: ReadonlyMap<string, EndpointRejection>): unknown {
    if (isShareRecoveryFailure(failure)) return failure
    const rejections = this.candidates.bases.map(base => observations.get(base))
    if (this.candidates.complete && rejections.length > 0 && rejections.every(
      rejection => rejection?.kind === 'terminal' || rejection?.kind === 'stopped',
    )) {
      const reports = rejections.map(rejection => rejection.failure)
      if (rejections.every(rejection => rejection.kind === 'stopped')) return new AllRelaysStoppedError(reports)
      if (reports.length === 1) return reports[0]
      return new AggregateError(reports,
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
      if (rejection.kind === 'stopped') this.#traceEligibility(rejection.failure, 'stop_probe_due')
      if (rejection.kind === 'cooldown') this.#traceEligibility(rejection.failure, 'cooldown_elapsed')
      return undefined
    }
    return rejection
  }
}
