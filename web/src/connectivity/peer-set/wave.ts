import type { PeerAttemptBudget } from './budget'
import type { PeerRecoveryClock, PeerRecoveryExhaustion, PeerRecoveryPolicy } from './contract'

export const PEER_DELAYED_OPPORTUNITY_MILLISECONDS = 10_000
export type PeerPathNotice = 'mapping-ready' | 'network-changed'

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
