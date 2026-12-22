import { cancelPeerAttempt, racePeerAttempt } from './attempt-race'
import { authoritativeAfterCancellation, isAttemptHandle } from './attempt-result'
import type { PeerRetryBackoff, PeerRetryDelay } from './backoff'
import type { PeerActivityClock, PeerAttemptBudget } from './budget'
import type {
  PeerAttemptContext,
  PeerAttemptHandle,
  PeerRecoveryAttemptFactory,
  PeerRecoveryAttemptRace,
  PeerRecoveryClock,
  PeerRecoveryExhaustion,
  PeerRecoveryPolicy,
  PeerRecoveryState,
  PeerRetryReason,
} from './contract'
import type { PeerProfilePlanner } from './profile-planner'
import type { PeerProviderFact } from './provider-facts'
import type { PeerRecoveryTrace } from './trace'
import { PeerRecoveryWave, type PeerPathNotice } from './wave'
import type { PeerRecoveryWaveTrigger } from '../diagnostics'
import {
  classifyPeerAttemptFailure,
  type PeerAdmittedLane,
  type PeerAttemptCancellationOwner,
  type PeerAttemptPhase,
  type PeerAttemptResult,
  type PeerFailureDecision,
  type ProtocolSessionTerminalSnapshot,
} from '../peer-failure'
import type { ConnectionPurpose } from '../signaling-codec'
import {
  equalDiagnosticIdentities,
  type PeerAttemptIdentity,
  type PeerPathIdentity,
  type ProtocolSessionIdentity,
} from '../../session/identities'
import type { PeerSlotLease } from '../../session/peer-slots/slots'

export type PeerWaveDemand = 'content' | 'browse' | 'none'

export type PeerWaveActiveState = Extract<
  PeerRecoveryState,
  { readonly kind: 'preparing-ice' | 'attempting' | 'waiting-retry' }
>

export type PeerWaveOutcome =
  | { readonly kind: 'admitted'; readonly lane: PeerAdmittedLane; readonly attemptId: PeerAttemptIdentity }
  | { readonly kind: 'exhausted'; readonly exhaustion: PeerRecoveryExhaustion; readonly waveOrdinal: number }
  | { readonly kind: 'browse-ended' }
  | { readonly kind: 'owner-cancelled' }
  | { readonly kind: 'lifecycle-cancelled'; readonly owner: PeerAttemptCancellationOwner }
  | { readonly kind: 'stop-path'; readonly reason: Extract<PeerFailureDecision, { readonly type: 'stop-path' }>['reason'] }
  | { readonly kind: 'stop-session'; readonly terminal: ProtocolSessionTerminalSnapshot }

export type PeerWaveStartResult =
  | { readonly kind: 'settled'; readonly outcome: PeerWaveOutcome }
  | { readonly kind: 'running'; readonly outcome: Promise<PeerWaveOutcome> }

export interface PeerWaveRunnerDependencies {
  readonly protocolSessionId: ProtocolSessionIdentity
  readonly peerPathId: PeerPathIdentity
  readonly purpose: ConnectionPurpose
  readonly attempts: PeerRecoveryAttemptFactory
  readonly slot: PeerSlotLease
  readonly policy: PeerRecoveryPolicy
  readonly clock: PeerRecoveryClock
  readonly activity: PeerActivityClock
  readonly backoff: PeerRetryBackoff
  readonly trace: PeerRecoveryTrace
  readonly budget: PeerAttemptBudget
  readonly profiles: PeerProfilePlanner
  readonly demand: () => PeerWaveDemand
  readonly onActiveState: (state: PeerWaveActiveState) => void
  readonly onAttemptReserved: () => void
}

type AttemptEvaluation =
  | PeerWaveOutcome
  | {
      readonly kind: 'wait-retry'
      readonly delay: number
      readonly minimum: number
      readonly reason: PeerRetryReason
    }

type AttemptStart =
  | { readonly kind: 'settled'; readonly outcome: PeerWaveOutcome }
  | { readonly kind: 'started'; readonly attempt: PeerAttemptHandle }

type RetryWaitStart =
  | { readonly kind: 'settled'; readonly outcome: PeerWaveOutcome }
  | { readonly kind: 'waiting'; readonly done: Promise<PeerWaveOutcome | undefined> }

const OWNER_CANCELLED: PeerWaveOutcome = Object.freeze({ kind: 'owner-cancelled' })
const BROWSE_ENDED: PeerWaveOutcome = Object.freeze({ kind: 'browse-ended' })
const STOP_LOCAL_CONTRACT: PeerWaveOutcome = Object.freeze({ kind: 'stop-path', reason: 'local-contract' })

/**
 * Owns supervisor-scoped wave numbering, session attempt counting, and immutable
 * execution dependencies so each bounded wave runs through a self-contained handle.
 */
export class PeerWaveRunner {
  readonly #deps: PeerWaveRunnerDependencies
  #waveOrdinal = 0
  #sessionAttempts = 0

  constructor(deps: PeerWaveRunnerDependencies) {
    this.#deps = deps
  }

  get sessionAttemptCount(): number {
    return this.#sessionAttempts
  }

  get lastWaveOrdinal(): number {
    return this.#waveOrdinal
  }

  createWave(trigger: PeerRecoveryWaveTrigger, rearmed: boolean): ActivePeerWave {
    const wave = new PeerRecoveryWave(
      ++this.#waveOrdinal,
      this.#deps.activity.now(),
      this.#deps.policy,
      this.#deps.budget,
    )
    return new ActivePeerWave(
      this.#deps,
      wave,
      trigger,
      rearmed,
      () => this.#sessionAttempts,
      () => ++this.#sessionAttempts,
    )
  }
}

/**
 * Encapsulates a single running recovery wave's internal execution state,
 * cancellation ownership, and attempt tracking. Starting a wave is explicitly
 * synchronous up to the first active state transition or immediate settlement.
 */
export class ActivePeerWave {
  readonly #deps: PeerWaveRunnerDependencies
  readonly #wave: PeerRecoveryWave
  readonly #controller = new AbortController()
  readonly #trigger: PeerRecoveryWaveTrigger
  readonly #rearmed: boolean
  readonly #currentSessionAttempts: () => number
  readonly #nextSessionAttempt: () => number
  #currentAttempt: PeerAttemptHandle | undefined
  #previousAttemptId: PeerAttemptIdentity | undefined
  #activeAttemptToken = 0
  #released = false

  constructor(
    deps: PeerWaveRunnerDependencies,
    wave: PeerRecoveryWave,
    trigger: PeerRecoveryWaveTrigger,
    rearmed: boolean,
    currentSessionAttempts: () => number,
    nextSessionAttempt: () => number,
  ) {
    this.#deps = deps
    this.#wave = wave
    this.#trigger = trigger
    this.#rearmed = rearmed
    this.#currentSessionAttempts = currentSessionAttempts
    this.#nextSessionAttempt = nextSessionAttempt
  }

  get cancelled(): boolean {
    return this.#controller.signal.aborted
  }

  notice(notice: PeerPathNotice): void {
    this.#wave.notice(notice)
  }

  cancel(owner: PeerAttemptCancellationOwner): void {
    cancelPeerAttempt(this.#currentAttempt, owner)
    this.#controller.abort(owner)
  }

  matchesCurrentAttempt(attemptId: PeerAttemptIdentity): boolean {
    return this.#currentAttempt !== undefined &&
      equalDiagnosticIdentities(attemptId, this.#currentAttempt.attemptId)
  }

  release(now: number): void {
    if (this.#released) return
    this.#released = true
    this.#currentAttempt = undefined
    this.#wave.release(now)
  }

  /**
   * Synchronously enters the wave's initial phase ('preparing-ice', 'waiting-retry',
   * or 'attempting') or returns an immediate sealed outcome so callers never rely
   * on implicit microtask timing to observe wave startup.
   */
  start(): PeerWaveStartResult {
    const { activity, trace } = this.#deps
    const trigger = this.#trigger
    activity.begin(this.#wave.startedAt)
    trace.emit(() => Object.freeze({
      stage: 'wave-started',
      waveOrdinal: this.#wave.ordinal,
      trigger,
    }))
    if (this.#rearmed && trigger !== 'detachment') {
      trace.emit(() => Object.freeze({
        stage: 'wave-rearmed',
        waveOrdinal: this.#wave.ordinal,
        trigger,
      }))
    }

    if (this.#needsICEPreparation()) {
      this.#deps.onActiveState({ kind: 'preparing-ice' })
      if (this.#signal.aborted) return { kind: 'settled', outcome: OWNER_CANCELLED }
      return { kind: 'running', outcome: this.#continueAfterICEPreparation() }
    }
    return this.#startAfterPreparation()
  }

  get #signal(): AbortSignal {
    return this.#controller.signal
  }

  #needsICEPreparation(): boolean {
    return this.#currentSessionAttempts() === 0 &&
      this.#deps.profiles.needsPreparation &&
      !this.#signal.aborted
  }

  #hasAttemptDemand(): boolean {
    const demand = this.#deps.demand()
    return demand === 'content' || (demand === 'browse' && this.#wave.attempts === 0)
  }

  #startAfterPreparation(): PeerWaveStartResult {
    const retainedDelay = this.#deps.backoff.retainedDelay(this.#deps.activity.now())
    if (retainedDelay > 0) {
      const wait = this.#beginRetryWait(retainedDelay, 'retained-backoff', 0)
      if (wait.kind === 'settled') return wait
      return { kind: 'running', outcome: this.#continueAfterWait(wait.done) }
    }
    return this.#startAttemptLoop()
  }

  async #continueAfterICEPreparation(): Promise<PeerWaveOutcome> {
    const outcome = await this.#deps.profiles.prepare(
      this.#deps.clock,
      this.#signal,
      this.#wave.waitBudget(this.#deps.activity.now()),
    )
    if (this.#signal.aborted) return OWNER_CANCELLED
    this.#deps.trace.emit(() => ({
      stage: 'ice-preparation',
      waveOrdinal: this.#wave.ordinal,
      outcome,
    }))

    return this.#startAfterPreparation().outcome
  }

  async #continueAfterWait(wait: Promise<PeerWaveOutcome | undefined>): Promise<PeerWaveOutcome> {
    const waited = await wait
    if (waited !== undefined) return waited
    const started = this.#startAttemptLoop()
    return started.outcome
  }

  #startAttemptLoop(): PeerWaveStartResult {
    const first = this.#beginNextAttempt()
    if (first.kind === 'settled') return first
    return { kind: 'running', outcome: this.#continueAttemptLoop(first.attempt) }
  }

  async #continueAttemptLoop(initialAttempt: PeerAttemptHandle): Promise<PeerWaveOutcome> {
    let attempt = initialAttempt
    let retryOrdinal = 0

    while (true) {
      const raced = await racePeerAttempt(
        attempt,
        this.#deps.clock,
        this.#wave.remaining(this.#deps.activity.now()),
        this.#signal,
        (candidate, owner) => cancelPeerAttempt(candidate, owner),
      )
      this.#activeAttemptToken += 1
      this.#currentAttempt = undefined

      const next = this.#evaluateRacedAttempt(raced, attempt.attemptId, retryOrdinal)
      if (next.kind !== 'wait-retry') return next
      const wait = this.#beginRetryWait(next.delay, next.reason, retryOrdinal, next.minimum)
      if (wait.kind === 'settled') return wait.outcome
      const waited = await wait.done
      if (waited !== undefined) return waited
      retryOrdinal += 1

      const subsequent = this.#beginNextAttempt()
      if (subsequent.kind === 'settled') return subsequent.outcome
      attempt = subsequent.attempt
    }
  }

  #evaluateRacedAttempt(
    raced: PeerRecoveryAttemptRace,
    attemptId: PeerAttemptIdentity,
    retryOrdinal: number,
  ): AttemptEvaluation {
    if (raced.type === 'owner-cancelled') return OWNER_CANCELLED
    if (raced.type === 'budget-expired') {
      return { kind: 'exhausted', exhaustion: raced.exhaustion, waveOrdinal: this.#wave.ordinal }
    }
    if (this.#signal.aborted && !authoritativeAfterCancellation(raced.result)) {
      return OWNER_CANCELLED
    }
    return this.#evaluateAttemptResult(raced.result, attemptId, retryOrdinal)
  }

  #beginNextAttempt(): AttemptStart {
    if (this.#signal.aborted || !this.#hasAttemptDemand()) {
      return { kind: 'settled', outcome: OWNER_CANCELLED }
    }
    const exhaustion = this.#wave.exhaustion(this.#deps.activity.now(), true)
    if (exhaustion !== undefined) {
      return {
        kind: 'settled',
        outcome: { kind: 'exhausted', exhaustion, waveOrdinal: this.#wave.ordinal },
      }
    }

    const attemptToken = ++this.#activeAttemptToken
    const attempt = this.#reserveAttempt(
      () => this.#activeAttemptToken === attemptToken && !this.#signal.aborted,
    )
    if (attempt === undefined) {
      this.#activeAttemptToken += 1
      return {
        kind: 'settled',
        outcome: this.#signal.aborted ? OWNER_CANCELLED : STOP_LOCAL_CONTRACT,
      }
    }
    this.#emitAttemptReplaced(attempt.attemptId)
    this.#previousAttemptId = attempt.attemptId
    return { kind: 'started', attempt }
  }

  #emitAttemptReplaced(currentAttemptId: PeerAttemptIdentity): void {
    const previousAttemptId = this.#previousAttemptId
    if (previousAttemptId === undefined) return
    this.#deps.trace.emit(
      () => Object.freeze({
        stage: 'attempt-replaced',
        waveOrdinal: this.#wave.ordinal,
        previousAttemptId,
      }),
      currentAttemptId,
    )
  }

  #reserveAttempt(isCurrentAttempt: () => boolean): PeerAttemptHandle | undefined {
    const { activity, attempts, budget, policy, profiles, slot } = this.#deps
    if (!budget.takeAttempt(activity.now())) return undefined
    this.#deps.onAttemptReserved()
    this.#wave.attempts += 1
    const waveAttemptOrdinal = this.#wave.attempts
    const sessionAttemptOrdinal = this.#nextSessionAttempt()
    const startedAt = activity.now()
    const iceProfile = profiles.select(this.#wave.ordinal, sessionAttemptOrdinal, startedAt)
    const context: PeerAttemptContext = Object.freeze({
      ...slot.next(),
      purpose: this.#deps.purpose === 'initial' && sessionAttemptOrdinal > 1 ? 'recovery' : this.#deps.purpose,
      admissionWaitBudgetMilliseconds: this.#wave.waitBudget(activity.now()),
      iceProfile,
      observeICEFact: (fact: PeerProviderFact) => profiles.observe(iceProfile, fact, activity.now()),
      protocolSessionId: this.#deps.protocolSessionId,
      peerPathId: this.#deps.peerPathId,
      waveOrdinal: this.#wave.ordinal,
      waveAttemptOrdinal,
      sessionAttemptOrdinal,
      negotiationBudgetMilliseconds: policy.negotiationBudgetMilliseconds,
      admissionBudgetMilliseconds: policy.admissionBudgetMilliseconds,
      phaseChanged: (phase: PeerAttemptPhase) => {
        if (phase !== 'negotiation' && phase !== 'admission') return
        if (!isCurrentAttempt()) return
        this.#deps.onActiveState({
          kind: 'attempting',
          phase,
          waveOrdinal: this.#wave.ordinal,
          waveAttemptOrdinal,
          sessionAttemptOrdinal,
        })
      },
    })
    this.#deps.onActiveState({
      kind: 'attempting',
      phase: 'negotiation',
      waveOrdinal: this.#wave.ordinal,
      waveAttemptOrdinal,
      sessionAttemptOrdinal,
    })
    if (this.#signal.aborted) return undefined

    try {
      const attempt = attempts.createAttempt(context)
      if (!isAttemptHandle(attempt)) return undefined
      this.#currentAttempt = attempt
      return attempt
    } catch {
      return undefined
    }
  }

  #evaluateAttemptResult(
    result: PeerAttemptResult,
    attemptId: PeerAttemptIdentity,
    retryOrdinal: number,
  ): AttemptEvaluation {
    if (result.type === 'admitted') {
      return { kind: 'admitted', lane: result.lane, attemptId }
    }
    if (result.type === 'lifecycle-cancelled') {
      return { kind: 'lifecycle-cancelled', owner: result.owner }
    }

    const decision = classifyPeerAttemptFailure(result.failure)
    this.#deps.trace.emit(
      () => Object.freeze({
        stage: 'retry-decided',
        waveOrdinal: this.#wave.ordinal,
        decision: decision.type,
        reason: decision.reason,
        authenticatedRetryAfterMilliseconds: decision.type === 'retry-attempt' &&
            decision.reason === 'admission-limited'
          ? decision.authenticatedRetryAfterMilliseconds
          : 0,
      }),
      attemptId,
    )
    switch (decision.type) {
      case 'stop-path':
        return { kind: 'stop-path', reason: decision.reason }
      case 'stop-session':
        return { kind: 'stop-session', terminal: decision.terminal }
    }
    if (this.#deps.purpose === 'throughput') {
      return { kind: 'exhausted', exhaustion: 'wave-attempt-budget', waveOrdinal: this.#wave.ordinal }
    }
    if (decision.reason === 'resource-deferred') {
      // The sender's bounded resource wait is not a failed negotiation. Elapsed
      // wave/session budgets and the tab's actual-start limits still apply.
      this.#wave.attempts -= 1
      this.#deps.budget.refundUnstartedAttempt()
    }
    if (this.#deps.demand() !== 'content') return BROWSE_ENDED

    const now = this.#deps.activity.now()
    this.#deps.backoff.retain(decision, now)
    const exhaustion = this.#wave.exhaustion(now, true)
    if (exhaustion !== undefined) {
      return { kind: 'exhausted', exhaustion, waveOrdinal: this.#wave.ordinal }
    }

    let backoff: PeerRetryDelay
    try {
      backoff = this.#deps.backoff.schedule(now, retryOrdinal, this.#wave.delayedOpportunity(now))
    } catch {
      return STOP_LOCAL_CONTRACT
    }
    this.#deps.trace.emit(
      () => Object.freeze({
        stage: 'backoff-scheduled',
        waveOrdinal: this.#wave.ordinal,
        retryOrdinal,
        ...backoff,
      }),
      attemptId,
    )
    const reason = result.failure.kind === 'local-transient' ? result.failure.reason : decision.reason
    const minimum = Math.max(backoff.localDelayMilliseconds, backoff.authenticatedRetryAfterMilliseconds)
    return {
      kind: 'wait-retry',
      delay: backoff.effectiveDelayMilliseconds,
      minimum,
      reason,
    }
  }

  #beginRetryWait(
    delay: number,
    reason: PeerRetryReason,
    retryOrdinal: number,
    minimum = delay,
  ): RetryWaitStart {
    const remaining = this.#wave.remaining(this.#deps.activity.now())
    if (delay > remaining.wave || delay > remaining.session) {
      return {
        kind: 'settled',
        outcome: {
          kind: 'exhausted',
          exhaustion: remaining.session <= remaining.wave
            ? 'session-elapsed-budget'
            : 'wave-elapsed-budget',
          waveOrdinal: this.#wave.ordinal,
        },
      }
    }
    this.#deps.onActiveState({
      kind: 'waiting-retry',
      waveOrdinal: this.#wave.ordinal,
      retryOrdinal,
      delayMilliseconds: delay,
      reason,
    })
    if (this.#signal.aborted) return { kind: 'settled', outcome: OWNER_CANCELLED }
    return { kind: 'waiting', done: this.#awaitRetryWait(delay, minimum) }
  }

  async #awaitRetryWait(delay: number, minimum: number): Promise<PeerWaveOutcome | undefined> {
    try {
      await this.#wave.waitForRetry(this.#deps.clock, this.#signal, delay, minimum)
    } catch {
      return this.#signal.aborted ? OWNER_CANCELLED : STOP_LOCAL_CONTRACT
    }
    if (this.#signal.aborted) return OWNER_CANCELLED
    const exhaustion = this.#wave.exhaustion(this.#deps.activity.now())
    return exhaustion === undefined
      ? undefined
      : { kind: 'exhausted', exhaustion, waveOrdinal: this.#wave.ordinal }
  }
}
