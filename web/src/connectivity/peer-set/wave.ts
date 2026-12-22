import type { PeerActivityClock, PeerAttemptBudget } from './budget'
import type { PeerRetryBackoff, PeerRetryDelay } from './backoff'
import type { PeerAttemptIdentity } from '../../session/identities'
import type { PeerAttemptFailure, PeerFailureDecision } from '../peer-failure'
import type { PeerRecoveryTrace } from './trace'
import type {
  PeerRecoveryClock,
  PeerRecoveryExhaustion,
  PeerRecoveryPolicy,
  PeerRecoveryState,
  PeerRetryReason,
} from './contract'

export const PEER_DELAYED_OPPORTUNITY_MILLISECONDS = 10_000
export type PeerPathNotice = 'mapping-ready' | 'network-changed'

export type PeerWaveRetryOutcome =
  | { readonly kind: 'ready' }
  | { readonly kind: 'cancelled' }
  | { readonly kind: 'contract-error' }
  | { readonly kind: 'exhausted'; readonly exhaustion: PeerRecoveryExhaustion }

export interface PeerWaveRetryEnvironment {
  readonly clock: PeerRecoveryClock
  readonly activity: PeerActivityClock
  readonly backoff: PeerRetryBackoff
  readonly trace: PeerRecoveryTrace
  readonly onWaitingRetry: (state: Extract<PeerRecoveryState, { readonly kind: 'waiting-retry' }>) => void
}

const READY: PeerWaveRetryOutcome = Object.freeze({ kind: 'ready' })
const CANCELLED: PeerWaveRetryOutcome = Object.freeze({ kind: 'cancelled' })
const CONTRACT_ERROR: PeerWaveRetryOutcome = Object.freeze({ kind: 'contract-error' })

/** A notice changes the next opportunity, never the wave's elapsed or attempt authority. */
export class PeerRecoveryWave {
  attempts = 0
  #notice: PeerPathNotice | undefined
  #waitingForMapping: AbortController | undefined
  readonly #reservation: ReturnType<PeerAttemptBudget['reserveElapsed']>

  readonly ordinal: number
  readonly startedAt: number
  readonly policy: PeerRecoveryPolicy
  readonly budget: PeerAttemptBudget

  constructor(ordinal: number, startedAt: number,
    policy: PeerRecoveryPolicy, budget: PeerAttemptBudget) {
    this.ordinal = ordinal
    this.startedAt = startedAt
    this.policy = policy
    this.budget = budget
    this.#reservation = budget.reserveElapsed(startedAt, policy.waveElapsedBudgetMilliseconds)
  }

  notice(notice: PeerPathNotice): void {
    this.#notice ??= notice
    this.#waitingForMapping?.abort()
  }

  // A hint releases only the extra hold for a late mapping. Local jitter and
  // authenticated RetryAfter must still elapse, even on repeated notices.
  async waitForRetry(clock: PeerRecoveryClock, signal: AbortSignal, delay: number, minimum: number): Promise<void> {
    if (minimum >= delay) {
      await clock.sleep(delay, signal)
      signal.throwIfAborted()
      return
    }
    const deadline = clock.now() + delay
    await clock.sleep(minimum, signal)
    signal.throwIfAborted()
    const remaining = deadline - clock.now()
    if (this.#notice !== undefined || remaining <= 0) return
    const pending = new AbortController()
    const cancel = () => pending.abort()
    this.#waitingForMapping = pending
    signal.addEventListener('abort', cancel, { once: true })
    try {
      await clock.sleep(remaining, pending.signal)
    } catch (error) {
      if (signal.aborted || !pending.signal.aborted) throw error
    } finally {
      signal.removeEventListener('abort', cancel)
      this.#waitingForMapping = undefined
    }
    signal.throwIfAborted()
  }

  waitForRetainedBackoff(env: PeerWaveRetryEnvironment, signal: AbortSignal): Promise<PeerWaveRetryOutcome> {
    const delay = env.backoff.retainedDelay(env.activity.now())
    if (delay === 0) return Promise.resolve(READY)
    return this.#waitWithBudget(env, delay, 'retained-backoff', 0, signal)
  }

  scheduleAndWaitForRetry(
    env: PeerWaveRetryEnvironment,
    decision: Extract<PeerFailureDecision, { readonly type: 'retry-attempt' }>,
    failure: PeerAttemptFailure,
    attemptId: PeerAttemptIdentity,
    retryOrdinal: number,
    signal: AbortSignal,
  ): Promise<PeerWaveRetryOutcome> {
    const now = env.activity.now()
    env.backoff.retain(decision, now)
    const exhaustion = this.exhaustion(now, true)
    if (exhaustion !== undefined) return Promise.resolve({ kind: 'exhausted', exhaustion })

    let backoff: PeerRetryDelay
    try {
      backoff = env.backoff.schedule(now, retryOrdinal, this.delayedOpportunity(now))
    } catch {
      return Promise.resolve(CONTRACT_ERROR)
    }
    env.trace.emit(
      () => Object.freeze({
        stage: 'backoff-scheduled',
        waveOrdinal: this.ordinal,
        retryOrdinal,
        ...backoff,
      }),
      attemptId,
    )
    const reason = failure.kind === 'local-transient' ? failure.reason : decision.reason
    const minimum = Math.max(backoff.localDelayMilliseconds, backoff.authenticatedRetryAfterMilliseconds)
    return this.#waitWithBudget(env, backoff.effectiveDelayMilliseconds, reason, retryOrdinal, signal, minimum)
  }

  async #waitWithBudget(
    env: PeerWaveRetryEnvironment,
    delay: number,
    reason: PeerRetryReason,
    retryOrdinal: number,
    signal: AbortSignal,
    minimum = delay,
  ): Promise<PeerWaveRetryOutcome> {
    const remaining = this.remaining(env.activity.now())
    if (delay > remaining.wave || delay > remaining.session) {
      return {
        kind: 'exhausted',
        exhaustion: remaining.session <= remaining.wave ? 'session-elapsed-budget' : 'wave-elapsed-budget',
      }
    }
    env.onWaitingRetry({
      kind: 'waiting-retry',
      waveOrdinal: this.ordinal,
      retryOrdinal,
      delayMilliseconds: delay,
      reason,
    })
    try {
      await this.waitForRetry(env.clock, signal, delay, minimum)
    } catch {
      return signal.aborted ? CANCELLED : CONTRACT_ERROR
    }
    if (signal.aborted) return CANCELLED
    const exhaustion = this.exhaustion(env.activity.now())
    return exhaustion === undefined ? READY : { kind: 'exhausted', exhaustion }
  }

  delayedOpportunity(now: number): number {
    if (this.#notice !== undefined || this.attempts !== this.policy.waveMaxAttempts - 1) return 0
    // Keep the last fresh start available for late mapping while preserving a full
    // attempt window. Tiny injected wave budgets have no delay capacity.
    const delay = Math.min(PEER_DELAYED_OPPORTUNITY_MILLISECONDS, Math.max(0,
      this.policy.waveElapsedBudgetMilliseconds - PeerRecoveryWave.opportunityMilliseconds(this.policy)))
    return Math.max(0, this.startedAt + delay - now)
  }

  static opportunityMilliseconds(policy: PeerRecoveryPolicy): number {
    return Math.min(policy.waveElapsedBudgetMilliseconds,
      policy.negotiationBudgetMilliseconds + policy.admissionBudgetMilliseconds)
  }

  static sessionExhaustion(budget: PeerAttemptBudget, policy: PeerRecoveryPolicy, now: number): PeerRecoveryExhaustion | undefined {
    const available = budget.available(now)
    if (available.attempts === 0) return 'session-attempt-budget'
    if (available.elapsedMilliseconds < PeerRecoveryWave.opportunityMilliseconds(policy)) return 'session-elapsed-budget'
    return undefined
  }

  /** Optional preparation and tab admission share the slack before a full negotiation. */
  waitBudget(now: number): number {
    const remaining = this.remaining(now)
    return Math.max(0, Math.min(remaining.wave, remaining.session) - PeerRecoveryWave.opportunityMilliseconds(this.policy))
  }

  remaining(now: number): { readonly wave: number; readonly session: number } {
    return {
      wave: Math.max(0, this.policy.waveElapsedBudgetMilliseconds - (now - this.startedAt)),
      session: this.#reservation.milliseconds === this.policy.waveElapsedBudgetMilliseconds
        ? Number.POSITIVE_INFINITY
        : Math.max(0, this.#reservation.milliseconds - (now - this.startedAt)),
    }
  }

  exhaustion(now: number, reserve = false): PeerRecoveryExhaustion | undefined {
    if (reserve) {
      if (this.budget.available(now).attempts === 0) return 'session-attempt-budget'
      if (this.attempts >= this.policy.waveMaxAttempts) return 'wave-attempt-budget'
      if (this.remaining(now).wave < PeerRecoveryWave.opportunityMilliseconds(this.policy)) return 'wave-elapsed-budget'
    }
    const remaining = this.remaining(now)
    if (remaining.session <= 0) return 'session-elapsed-budget'
    return remaining.wave <= 0 ? 'wave-elapsed-budget' : undefined
  }

  release(now: number): void { this.#reservation.release(now - this.startedAt, now) }
}
