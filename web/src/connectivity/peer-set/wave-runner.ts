import { cancelPeerAttempt, racePeerAttempt } from './attempt-race'
import { isAttemptHandle } from './attempt-result'
import type { PeerRetryBackoff, PeerRetryDelay } from './backoff'
import type { PeerActivityClock, PeerAttemptBudget } from './budget'
import type {
  PeerAttemptContext,
  PeerAttemptHandle,
  PeerRecoveryAttemptFactory,
  PeerRecoveryClock,
  PeerRecoveryExhaustion,
  PeerRecoveryPolicy,
  PeerRecoveryState,
  PeerRetryReason,
} from './contract'
import type { PeerProfilePlanner } from './profile-planner'
import type { PeerProviderFact } from './provider-facts'
import type { PeerRecoveryTrace } from './trace'
import type { PeerRecoveryWave } from './wave'
import type { ConnectionPurpose } from '../signaling-codec'
import {
  classifyPeerAttemptFailure,
  type PeerAdmittedLane,
  type PeerAttemptCancellationOwner,
  type PeerAttemptPhase,
  type PeerAttemptResult,
  type PeerFailureDecision,
  type ProtocolSessionTerminalSnapshot,
} from '../peer-failure'
import type {
  PeerAttemptIdentity,
  PeerPathIdentity,
  ProtocolSessionIdentity,
} from '../../session/identities'
import type { PeerSlotLease } from '../../session/peer-slots/slots'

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

export interface PeerWaveExecution {
  readonly protocolSessionId: ProtocolSessionIdentity
  readonly peerPathId: PeerPathIdentity
  readonly purpose: ConnectionPurpose
  readonly wave: PeerRecoveryWave
  readonly signal: AbortSignal
  readonly attempts: PeerRecoveryAttemptFactory
  readonly slot: PeerSlotLease
  readonly policy: PeerRecoveryPolicy
  readonly clock: PeerRecoveryClock
  readonly activity: PeerActivityClock
  readonly backoff: PeerRetryBackoff
  readonly trace: PeerRecoveryTrace
  readonly budget: PeerAttemptBudget
  readonly profiles: PeerProfilePlanner
  readonly hasTerminal: () => boolean
  readonly hasContentDemand: () => boolean
  readonly hasAttemptDemand: (waveAttempts: number) => boolean
  readonly currentSessionAttempts: () => number
  readonly nextSessionAttemptOrdinal: () => number
  readonly onActiveState: (state: PeerWaveActiveState) => void
  readonly onAttemptReserved: () => void
  readonly onAttemptStarted: (attempt: PeerAttemptHandle) => void
  readonly onAttemptSettled: () => void
}

const OWNER_CANCELLED: PeerWaveOutcome = Object.freeze({ kind: 'owner-cancelled' })
const BROWSE_ENDED: PeerWaveOutcome = Object.freeze({ kind: 'browse-ended' })
const STOP_LOCAL_CONTRACT: PeerWaveOutcome = Object.freeze({ kind: 'stop-path', reason: 'local-contract' })

/**
 * Executes a single bounded recovery wave and returns its sealed terminal
 * outcome so all supervisor state transitions stay owned by PeerRecoverySupervisor.
 */
export function runPeerRecoveryWave(execution: PeerWaveExecution): Promise<PeerWaveOutcome> {
  if (!needsWaveICEPreparation(execution) && execution.backoff.retainedDelay(execution.activity.now()) === 0) {
    // Skip extra async wrapper hops on the hot path so an ordinary wave leaves
    // 'idle' synchronously and settles failures without extra microtask latency.
    return runWaveAttemptLoop(execution)
  }
  return runPreparedPeerRecoveryWave(execution)
}

async function runPreparedPeerRecoveryWave(execution: PeerWaveExecution): Promise<PeerWaveOutcome> {
  if (needsWaveICEPreparation(execution)) {
    const prepared = await prepareWaveICE(execution)
    if (prepared !== undefined) return prepared
  }

  const retainedDelay = execution.backoff.retainedDelay(execution.activity.now())
  if (retainedDelay > 0) {
    const retained = await waitForRetryWithBudget(
      execution,
      retainedDelay,
      'retained-backoff',
      0,
      execution.signal,
    )
    if (retained !== undefined) return retained
  }

  return runWaveAttemptLoop(execution)
}

function needsWaveICEPreparation(execution: PeerWaveExecution): boolean {
  return execution.currentSessionAttempts() === 0 &&
    execution.profiles.needsPreparation &&
    !execution.signal.aborted
}

async function prepareWaveICE(execution: PeerWaveExecution): Promise<PeerWaveOutcome | undefined> {
  const { wave, signal } = execution
  execution.onActiveState({ kind: 'preparing-ice' })
  const outcome = await execution.profiles.prepare(
    execution.clock,
    signal,
    wave.waitBudget(execution.activity.now()),
  )
  if (signal.aborted) return OWNER_CANCELLED
  execution.trace.emit(() => ({ stage: 'ice-preparation', waveOrdinal: wave.ordinal, outcome }))
  return undefined
}

async function runWaveAttemptLoop(execution: PeerWaveExecution): Promise<PeerWaveOutcome> {
  const { wave, signal } = execution
  let retryOrdinal = 0
  let previousAttemptId: PeerAttemptIdentity | undefined
  let activeAttemptToken = 0

  while (!signal.aborted && !execution.hasTerminal() && execution.hasAttemptDemand(wave.attempts)) {
    const exhaustion = wave.exhaustion(execution.activity.now(), true)
    if (exhaustion !== undefined) {
      return { kind: 'exhausted', exhaustion, waveOrdinal: wave.ordinal }
    }

    const attemptToken = ++activeAttemptToken
    const attempt = reserveAttempt(
      execution,
      () => activeAttemptToken === attemptToken && !signal.aborted,
    )
    if (attempt === undefined) {
      activeAttemptToken += 1
      return STOP_LOCAL_CONTRACT
    }
    emitAttemptReplaced(execution, previousAttemptId, attempt.attemptId)
    previousAttemptId = attempt.attemptId

    const raced = await racePeerAttempt(
      attempt,
      execution.clock,
      wave.remaining(execution.activity.now()),
      signal,
      (candidate, owner) => cancelPeerAttempt(candidate, owner),
    )
    activeAttemptToken += 1
    execution.onAttemptSettled()

    if (raced.type === 'owner-cancelled') return OWNER_CANCELLED
    if (raced.type === 'budget-expired') {
      return { kind: 'exhausted', exhaustion: raced.exhaustion, waveOrdinal: wave.ordinal }
    }
    const next = evaluateAttemptResult(execution, raced.result, attempt.attemptId, retryOrdinal)
    if (next.kind !== 'wait-retry') return next
    const waited = await waitForRetryWithBudget(
      execution,
      next.delay,
      next.reason,
      retryOrdinal,
      signal,
      next.minimum,
    )
    if (waited !== undefined) return waited
    retryOrdinal += 1
  }

  return OWNER_CANCELLED
}

function emitAttemptReplaced(
  execution: PeerWaveExecution,
  previousAttemptId: PeerAttemptIdentity | undefined,
  currentAttemptId: PeerAttemptIdentity,
): void {
  if (previousAttemptId === undefined) return
  execution.trace.emit(
    () => Object.freeze({
      stage: 'attempt-replaced',
      waveOrdinal: execution.wave.ordinal,
      previousAttemptId,
    }),
    currentAttemptId,
  )
}

function reserveAttempt(
  execution: PeerWaveExecution,
  isCurrentAttempt: () => boolean,
): PeerAttemptHandle | undefined {
  const { wave } = execution
  if (!execution.budget.takeAttempt(execution.activity.now())) return undefined
  execution.onAttemptReserved()
  wave.attempts += 1
  const waveAttemptOrdinal = wave.attempts
  const sessionAttemptOrdinal = execution.nextSessionAttemptOrdinal()
  const startedAt = execution.activity.now()
  const iceProfile = execution.profiles.select(wave.ordinal, sessionAttemptOrdinal, startedAt)
  const context: PeerAttemptContext = Object.freeze({
    ...execution.slot.next(),
    purpose: execution.purpose === 'initial' && sessionAttemptOrdinal > 1 ? 'recovery' : execution.purpose,
    admissionWaitBudgetMilliseconds: wave.waitBudget(execution.activity.now()),
    iceProfile,
    observeICEFact: (fact: PeerProviderFact) => execution.profiles.observe(iceProfile, fact, execution.activity.now()),
    protocolSessionId: execution.protocolSessionId,
    peerPathId: execution.peerPathId,
    waveOrdinal: wave.ordinal,
    waveAttemptOrdinal,
    sessionAttemptOrdinal,
    negotiationBudgetMilliseconds: execution.policy.negotiationBudgetMilliseconds,
    admissionBudgetMilliseconds: execution.policy.admissionBudgetMilliseconds,
    phaseChanged: (phase: PeerAttemptPhase) => {
      if (phase !== 'negotiation' && phase !== 'admission') return
      if (!isCurrentAttempt()) return
      execution.onActiveState({
        kind: 'attempting',
        phase,
        waveOrdinal: wave.ordinal,
        waveAttemptOrdinal,
        sessionAttemptOrdinal,
      })
    },
  })
  execution.onActiveState({
    kind: 'attempting',
    phase: 'negotiation',
    waveOrdinal: wave.ordinal,
    waveAttemptOrdinal,
    sessionAttemptOrdinal,
  })

  try {
    const attempt = execution.attempts.createAttempt(context)
    if (!isAttemptHandle(attempt)) return undefined
    execution.onAttemptStarted(attempt)
    return attempt
  } catch {
    return undefined
  }
}

type AttemptEvaluation =
  | PeerWaveOutcome
  | {
      readonly kind: 'wait-retry'
      readonly delay: number
      readonly minimum: number
      readonly reason: PeerRetryReason
    }

function evaluateAttemptResult(
  execution: PeerWaveExecution,
  result: PeerAttemptResult,
  attemptId: PeerAttemptIdentity,
  retryOrdinal: number,
): AttemptEvaluation {
  const { wave } = execution
  if (result.type === 'admitted') {
    return { kind: 'admitted', lane: result.lane, attemptId }
  }
  if (result.type === 'lifecycle-cancelled') {
    return { kind: 'lifecycle-cancelled', owner: result.owner }
  }

  const decision = classifyPeerAttemptFailure(result.failure)
  execution.trace.emit(
    () => Object.freeze({
      stage: 'retry-decided',
      waveOrdinal: wave.ordinal,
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
  if (execution.purpose === 'throughput') {
    return { kind: 'exhausted', exhaustion: 'wave-attempt-budget', waveOrdinal: wave.ordinal }
  }
  if (decision.reason === 'resource-deferred') {
    // The sender's bounded resource wait is not a failed negotiation. Elapsed
    // wave/session budgets and the tab's actual-start limits still apply.
    wave.attempts -= 1
    execution.budget.refundUnstartedAttempt()
  }
  if (!execution.hasContentDemand()) return BROWSE_ENDED

  const now = execution.activity.now()
  execution.backoff.retain(decision, now)
  const exhaustion = wave.exhaustion(now, true)
  if (exhaustion !== undefined) {
    return { kind: 'exhausted', exhaustion, waveOrdinal: wave.ordinal }
  }

  let backoff: PeerRetryDelay
  try {
    backoff = execution.backoff.schedule(now, retryOrdinal, wave.delayedOpportunity(now))
  } catch {
    return STOP_LOCAL_CONTRACT
  }
  execution.trace.emit(
    () => Object.freeze({
      stage: 'backoff-scheduled',
      waveOrdinal: wave.ordinal,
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

async function waitForRetryWithBudget(
  execution: PeerWaveExecution,
  delay: number,
  reason: PeerRetryReason,
  retryOrdinal: number,
  signal: AbortSignal,
  minimum = delay,
): Promise<PeerWaveOutcome | undefined> {
  const { wave } = execution
  const remaining = wave.remaining(execution.activity.now())
  if (delay > remaining.wave || delay > remaining.session) {
    return {
      kind: 'exhausted',
      exhaustion: remaining.session <= remaining.wave
        ? 'session-elapsed-budget'
        : 'wave-elapsed-budget',
      waveOrdinal: wave.ordinal,
    }
  }
  execution.onActiveState({
    kind: 'waiting-retry',
    waveOrdinal: wave.ordinal,
    retryOrdinal,
    delayMilliseconds: delay,
    reason,
  })
  try {
    await wave.waitForRetry(execution.clock, signal, delay, minimum)
  } catch {
    return signal.aborted ? OWNER_CANCELLED : STOP_LOCAL_CONTRACT
  }
  if (signal.aborted) return OWNER_CANCELLED
  const exhaustion = wave.exhaustion(execution.activity.now())
  return exhaustion === undefined
    ? undefined
    : { kind: 'exhausted', exhaustion, waveOrdinal: wave.ordinal }
}
