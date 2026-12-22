import { PeerRetryBackoff } from './backoff'
import { PeerActivityClock, PeerAttemptBudget } from './budget'
import {
  browserPeerRecoveryClock,
  createPeerRecoveryPolicy,
  PEER_BROWSE_RETENTION_MILLISECONDS,
  PEER_BUDGET_REFILL_MILLISECONDS,
  requirePeerRecoveryCorrelation,
  type PeerLaneDetachment,
  type PeerRecoveryActivation,
  type PeerRecoveryClock,
  type PeerRecoveryExhaustion as RecoveryExhaustion,
  type PeerRecoveryPendingWave as PendingWave,
  type PeerRecoveryPolicy,
  type PeerRecoveryState,
  type PeerRecoverySupervisorOptions,
} from './contract'
import { PeerProfilePlanner } from './profile-planner'
import { PeerRecoveryRearmer, type PeerRearmNoticeSource } from './rearm'
import { PeerRecoveryTrace } from './trace'
import { PeerRecoveryWave, type PeerPathNotice } from './wave'
import {
  PeerWaveRunner,
  type ActivePeerWave,
  type PeerWaveActiveState,
  type PeerWaveDemand,
  type PeerWaveOutcome,
  type PeerWaveStartResult,
} from './wave-runner'
import type { PeerRecoveryWaveTrigger } from '../diagnostics'
import {
  classifyPeerAttemptFailure,
  type PeerAdmittedLane,
  type PeerAttemptCancellationOwner,
  type PeerFailureDecision,
  type ProtocolSessionTerminalSnapshot,
} from '../peer-failure'
import type { ConnectionPurpose } from '../signaling-codec'
import {
  createPeerPathIdentityValue,
  createProtocolSessionIdentity,
  equalDiagnosticIdentities,
  type PeerAttemptIdentity,
  type PeerPathIdentity,
  type ProtocolSessionIdentity,
} from '../../session/identities'
import type { PeerSlotLease } from '../../session/peer-slots/slots'

export * from './contract'
export { BrowserPeerRecoveryRearmSource } from './rearm'

export class PeerRecoverySupervisor {
  readonly #protocolSessionId: ProtocolSessionIdentity
  readonly #peerPathId: PeerPathIdentity
  readonly #purpose: ConnectionPurpose
  readonly #slot: PeerSlotLease
  readonly #policy: PeerRecoveryPolicy
  readonly #clock: PeerRecoveryClock
  readonly #trace: PeerRecoveryTrace
  readonly #budget: PeerAttemptBudget
  readonly #profiles: PeerProfilePlanner
  readonly #onUnavailable: () => void
  readonly #observeState: ((state: PeerRecoveryState) => void) | undefined
  readonly #rearm = new PeerRecoveryRearmer()
  readonly #releaseLane: ((lane: PeerAdmittedLane) => void) | undefined
  readonly #activity: PeerActivityClock
  readonly #waves: PeerWaveRunner
  #activeWave: ActivePeerWave | undefined
  #browseCount = 0
  #prewarmed = false
  #idleTimer: AbortController | undefined
  #state: PeerRecoveryState = Object.freeze({ kind: 'idle' })
  #task: Promise<void> | undefined
  #currentLane: PeerAdmittedLane | undefined
  #detachedAdmission: (PeerLaneDetachment & { readonly attemptId: PeerAttemptIdentity }) | undefined
  #activationCount = 0
  #terminal: ProtocolSessionTerminalSnapshot | undefined
  #pendingWave: PendingWave | undefined

  constructor(options: PeerRecoverySupervisorOptions) {
    requirePeerRecoveryCorrelation(options.protocolSessionId, options.peerPathId)
    this.#protocolSessionId = createProtocolSessionIdentity(options.protocolSessionId.copyBytes())
    this.#peerPathId = createPeerPathIdentityValue(options.peerPathId.copyBytes())
    this.#purpose = options.purpose ?? 'initial'
    this.#slot = options.slot
    this.#policy = createPeerRecoveryPolicy(this.#purpose === 'throughput'
      ? { ...options.policy, waveMaxAttempts: 1 } : options.policy)
    this.#clock = options.clock ?? browserPeerRecoveryClock
    this.#activity = new PeerActivityClock(() => this.#clock.now())
    const backoff = new PeerRetryBackoff(this.#policy, options.random ?? Math.random)
    this.#trace = new PeerRecoveryTrace(this.#protocolSessionId, this.#peerPathId, options.trace)
    this.#profiles = new PeerProfilePlanner(options.endpoints, options.network)
    this.#onUnavailable = options.onUnavailable ?? (() => undefined)
    this.#observeState = options.observeState
    this.#budget = (this.#purpose === 'throughput' ? undefined : options.budget) ?? new PeerAttemptBudget(
      this.#policy.sessionMaxAttempts,
      this.#policy.sessionActiveElapsedBudgetMilliseconds,
      PEER_BUDGET_REFILL_MILLISECONDS,
    )
    this.#releaseLane = options.releaseLane
    this.#waves = new PeerWaveRunner({
      protocolSessionId: this.#protocolSessionId,
      peerPathId: this.#peerPathId,
      purpose: this.#purpose,
      attempts: options.attempts,
      slot: this.#slot,
      policy: this.#policy,
      clock: this.#clock,
      activity: this.#activity,
      backoff,
      trace: this.#trace,
      budget: this.#budget,
      profiles: this.#profiles,
      demand: () => this.#demand(),
      onActiveState: (state) => this.#setActiveState(state),
      onAttemptReserved: () => {
        this.#detachedAdmission = undefined
        this.#rearm.onAttemptReserved()
      },
    })
    if (this.#purpose !== 'throughput') {
      this.#rearm.attachSource(options.rearmSource, () => this.networkChanged())
    }
  }

  get state(): PeerRecoveryState {
    return this.#state
  }

  get pending(): boolean {
    return this.#state.kind === 'preparing-ice' || this.#state.kind === 'attempting' || this.#state.kind === 'waiting-retry'
  }

  get sessionAttemptCount(): number {
    return this.#waves.sessionAttemptCount
  }

  get sessionActiveElapsedMilliseconds(): number {
    return this.#activity.elapsed()
  }

  activate(): PeerRecoveryActivation {
    this.#idleTimer?.abort()
    const wasInactive = this.#activationCount === 0
    this.#activationCount += 1
    if (this.#terminal !== undefined || this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped') this.#onUnavailable()
    const shouldRearm = this.#state.kind === 'quiescent' || this.#state.kind === 'session-exhausted'
    if ((this.#state.kind === 'idle' && !this.#hasActiveWave()) || shouldRearm) {
      this.#scheduleWave('activation', shouldRearm)
    } else if (
      wasInactive && this.#activeWave !== undefined &&
      this.#terminal === undefined &&
      this.pending &&
      this.#activeWave.cancelled
    ) {
      // A new click arriving while the last-click cancellation joins owns the next wave.
      this.#pendingWave = Object.freeze({ trigger: 'activation', rearmed: false })
    }
    let closed = false
    return Object.freeze({
      close: () => {
        if (closed) return
        closed = true
        this.#activationClosed()
      },
    })
  }

  networkChanged(): void {
    // Single-shot throughput paths and terminal supervisors never rearm;
    // ignoring local notices keeps them from rotating a shared PeerNetworkGeneration.
    if (
      this.#purpose === 'throughput' ||
      this.#terminal !== undefined ||
      this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped'
    ) return
    const now = this.#activity.now()
    this.#profiles.networkChanged(now)
    this.#handlePathNotice('local-network-changed', now)
  }

  pathChanged(notice: PeerPathNotice = 'mapping-ready'): void {
    this.#handlePathNotice(
      notice === 'network-changed' ? 'remote-network-changed' : 'mapping-ready',
      this.#activity.now(),
    )
  }

  /** Browsing owns one bounded opportunity, and content takes over that same attempt. */
  browse(): PeerRecoveryActivation {
    this.#browseCount += 1
    if (!this.#prewarmed && this.#state.kind === 'idle' && !this.#hasActiveWave()) {
      this.#prewarmed = true
      this.#scheduleWave('activation', false)
    }
    let closed = false
    return Object.freeze({
      close: () => {
        if (closed) return
        closed = true
        this.#browseCount -= 1
        if (this.#browseCount === 0 && this.#activationCount === 0) {
          this.#cancelWave('last-activation')
          this.#releaseIdleLane()
        }
      },
    })
  }

  peerDetached(detachment: PeerLaneDetachment): boolean {
    if (this.#state.kind === 'attempting' && detachment.attemptId !== undefined &&
      equalDiagnosticIdentities(detachment.protocolSessionId, this.#protocolSessionId) &&
      equalDiagnosticIdentities(detachment.peerPathId, this.#peerPathId) &&
      this.#activeWave?.matchesCurrentAttempt(detachment.attemptId)) {
      // Publication can synchronously retire a lane before its attempt promise settles.
      // Keep that exact admission's terminal fact until the owner consumes the result.
      this.#detachedAdmission ??= { ...detachment, attemptId: detachment.attemptId }
      return true
    }
    if (this.#state.kind !== 'admitted' || !this.#matchesCurrentLane(detachment)) return false
    this.#currentLane = undefined
    this.#idleTimer?.abort()
    this.#trace.emit(
      () => Object.freeze({ stage: 'peer-detached' }),
      undefined,
      detachment,
    )
    if (this.#terminal !== undefined) {
      this.#stopSession(this.#terminal)
    } else if (this.#activationCount > 0) {
      // #scheduleWave synchronously transitions into the next wave's initial active
      // state or settles immediately, so live detachment never leaves 'admitted' stale.
      this.#scheduleWave('detachment', false)
    } else if (this.#state.kind === 'admitted') {
      this.#setState({ kind: 'idle' })
    }
    return true
  }

  async sessionTerminated(terminal: ProtocolSessionTerminalSnapshot): Promise<void> {
    if (this.#terminal !== undefined) {
      await this.join().catch(() => undefined)
      this.#stopSession(this.#terminal)
      return
    }
    const decision = classifyPeerAttemptFailure({ kind: 'session-terminal', terminal })
    if (decision.type !== 'stop-session') {
      this.#stopPath('untyped-failure')
      return
    }
    this.#terminal = decision.terminal
    this.#pendingWave = undefined
    this.#idleTimer?.abort()
    this.#rearm.dispose()
    this.#cancelWave('runtime-stop')
    await this.join().catch(() => undefined)
    this.#stopSession(decision.terminal)
  }

  close(): Promise<void> {
    return this.sessionTerminated(Object.freeze({
      authority: 'protocol-session-terminal',
      code: 'generation-retired',
    })).finally(() => this.#slot.close())
  }

  join(): Promise<void> {
    return this.#task ?? Promise.resolve()
  }

  #demand(): PeerWaveDemand {
    if (this.#activationCount > 0) return 'content'
    return this.#browseCount > 0 ? 'browse' : 'none'
  }

  #setState(state: PeerRecoveryState): void {
    this.#state = Object.freeze(state)
    try { this.#observeState?.(this.#state) } catch { /* Presentation cannot own recovery. */ }
  }

  #setActiveState(state: PeerWaveActiveState): void {
    if (this.#terminal !== undefined || this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped') return
    this.#setState(state)
  }

  #hasActiveWave(): boolean {
    return this.#task !== undefined
  }

  #hasSessionBudget(now: number): boolean {
    return PeerRecoveryWave.sessionExhaustion(this.#budget, this.#policy, now) === undefined
  }

  #handlePathNotice(source: PeerRearmNoticeSource, now: number): void {
    if (this.#activationCount === 0 || this.#terminal !== undefined ||
      this.#state.kind === 'admitted' || this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped') return
    const canRearmNow = (this.#state.kind === 'quiescent' || this.#state.kind === 'session-exhausted') &&
      this.#hasSessionBudget(now)
    const directive = this.#rearm.onNotice({
      source,
      now,
      waveActive: this.#hasActiveWave(),
      canRearmNow,
      allowNetworkRearm: this.#purpose !== 'throughput',
    })
    if (directive.kind === 'notify-wave') this.#activeWave?.notice(directive.notice)
    else if (directive.kind === 'rearm-now') this.#scheduleWave('network-change', true)
  }

  #activationClosed(): void {
    if (this.#activationCount === 0) return
    this.#activationCount -= 1
    if (this.#activationCount > 0) return
    this.#rearm.reset()
    if (this.#state.kind === 'admitted') {
      this.#retainIdleLane()
      return
    }
    if (this.#browseCount > 0) return
    if (this.pending) {
      this.#cancelWave('last-activation')
      return
    }
    if (this.#state.kind === 'quiescent') this.#setState({ kind: 'idle' })
  }

  #scheduleWave(trigger: PeerRecoveryWaveTrigger, rearmed: boolean): void {
    if (this.#terminal !== undefined || this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped') return
    if (this.#purpose === 'throughput' && this.#waves.sessionAttemptCount > 0) {
      this.#exhaust('wave-attempt-budget', false)
      return
    }
    if (this.#hasActiveWave()) {
      this.#pendingWave ??= Object.freeze({ trigger, rearmed })
      return
    }
    const sessionExhaustion = PeerRecoveryWave.sessionExhaustion(this.#budget, this.#policy, this.#activity.now())
    if (sessionExhaustion !== undefined) {
      this.#exhaust(sessionExhaustion, true)
      return
    }
    this.#rearm.onWaveStarted()
    // Bind #task and #activeWave before wave startup invokes any synchronous
    // observer or attempt-factory hook so re-entrant join()/cancel() stay consistent.
    let finishTask!: () => void
    const task = new Promise<void>((resolve) => { finishTask = resolve })
    const activeWave = this.#waves.createWave(trigger, rearmed)
    this.#task = task
    this.#activeWave = activeWave
    this.#runWave(activeWave, task, finishTask)
  }

  #runWave(
    activeWave: ActivePeerWave,
    task: Promise<void>,
    finishTask: () => void,
  ): void {
    let started: PeerWaveStartResult
    try {
      started = activeWave.start()
    } catch {
      this.#finishWave(activeWave, task, finishTask, { kind: 'stop-path', reason: 'local-contract' })
      return
    }
    if (started.kind === 'settled') {
      this.#finishWave(activeWave, task, finishTask, started.outcome)
      return
    }
    void started.outcome.then(
      (outcome) => this.#finishWave(activeWave, task, finishTask, outcome),
      () => this.#finishWave(activeWave, task, finishTask, { kind: 'stop-path', reason: 'local-contract' }),
    )
  }

  #finishWave(
    activeWave: ActivePeerWave,
    task: Promise<void>,
    finishTask: () => void,
    outcome: PeerWaveOutcome,
  ): void {
    let outcomeHandedOff = false
    try {
      const finishedAt = this.#activity.now()
      // Release wave ownership and #task atomically before publishing the outcome
      // so observers and same-turn microtasks never see a torn post-wave state.
      this.#releaseWave(activeWave, task, finishedAt)
      outcomeHandedOff = true
      this.#completeWave(outcome, activeWave.cancelled, finishedAt)
    } catch {
      this.#releaseWaveSafely(activeWave, task)
      if (!outcomeHandedOff && outcome.kind === 'admitted') {
        try {
          this.#releaseLane?.(outcome.lane)
        } catch {
          // Best-effort lane cleanup cannot block terminal path teardown or join().
        }
      }
      this.#stopPath('local-contract')
    } finally {
      this.#releaseWaveSafely(activeWave, task)
      finishTask()
    }
  }

  #releaseWave(
    activeWave: ActivePeerWave,
    task: Promise<void>,
    now: number,
  ): void {
    const ownsWave = this.#activeWave === activeWave
    if (ownsWave) this.#activeWave = undefined
    if (this.#task === task) this.#task = undefined
    if (!ownsWave) return
    try {
      activeWave.release(now)
    } finally {
      this.#activity.pause()
    }
  }

  #releaseWaveSafely(activeWave: ActivePeerWave, task: Promise<void>): void {
    const ownsWave = this.#activeWave === activeWave
    if (ownsWave) this.#activeWave = undefined
    if (this.#task === task) this.#task = undefined
    if (!ownsWave) return
    try {
      activeWave.release(this.#activity.now())
    } catch {
      // A broken clock cannot leave #activeWave, #task, or join() permanently stuck.
    }
    try {
      this.#activity.pause()
    } catch {
      // Path teardown still completes even if the injected clock is non-monotonic.
    }
  }

  #completeWave(outcome: PeerWaveOutcome, cancelled: boolean, finishedAt: number): void {
    const pending = this.#pendingWave
    this.#pendingWave = undefined
    const exhausted = outcome.kind === 'exhausted'
    if (exhausted) this.#rearm.recordExhaustedWaveEnd(finishedAt)
    const rearmForNetwork = this.#rearm.consumePendingNetworkRearm(
      exhausted && this.#hasSessionBudget(finishedAt),
    )

    this.#settleWaveOutcome(outcome, cancelled)

    // Re-entrant observers inside #settleWaveOutcome may have already started the
    // next wave or stopped the path/session; never layer another wave on top.
    if (
      this.#hasActiveWave() ||
      this.#terminal !== undefined ||
      this.#activationCount === 0 ||
      this.#state.kind === 'admitted' ||
      this.#state.kind === 'path-stopped' ||
      this.#state.kind === 'session-stopped'
    ) return

    if (pending !== undefined) this.#scheduleWave(pending.trigger, pending.rearmed)
    else if (rearmForNetwork) this.#scheduleWave('network-change', true)
    else if (this.#state.kind === 'quiescent' || this.#state.kind === 'session-exhausted') {
      this.#rearmWhenAvailable()
    }
  }

  #settleWaveOutcome(outcome: PeerWaveOutcome, cancelled: boolean): void {
    switch (outcome.kind) {
      case 'admitted':
        this.#settleAdmission(outcome.lane, outcome.attemptId, cancelled)
        return
      case 'exhausted':
        this.#exhaust(outcome.exhaustion, false, outcome.waveOrdinal)
        return
      case 'browse-ended':
        this.#setState({ kind: 'idle' })
        return
      case 'owner-cancelled':
        this.#settleOwnerCancellation()
        return
      case 'lifecycle-cancelled':
        this.#settleLifecycleCancellation(outcome.owner)
        return
      case 'stop-path':
        this.#stopPath(outcome.reason)
        return
      case 'stop-session':
        this.#terminal = outcome.terminal
        this.#stopSession(outcome.terminal)
        return
    }
  }

  #settleAdmission(lane: PeerAdmittedLane, attemptId: PeerAttemptIdentity, cancelled: boolean): void {
    if (this.#admissionObsolete(cancelled)) {
      this.#releaseLane?.(lane)
      this.#settleOwnerCancellation()
      return
    }
    const detached = this.#detachedAdmission
    if (detached !== undefined && equalDiagnosticIdentities(detached.attemptId, attemptId) &&
      detached.laneId === lane.laneId && detached.laneEpoch === lane.laneEpoch) {
      this.#detachedAdmission = undefined
      this.#trace.emit(() => Object.freeze({ stage: 'peer-detached' }), attemptId, detached)
      if (this.#activationCount > 0) this.#scheduleWave('detachment', false)
      else this.#setState({ kind: 'idle' })
      return
    }
    this.#currentLane = Object.freeze({ ...lane })
    this.#rearm.onAdmitted()
    this.#setState({ kind: 'admitted', lane: this.#currentLane })
    if (this.#activationCount === 0 && this.#currentLane !== undefined) this.#retainIdleLane()
  }

  #admissionObsolete(cancelled: boolean): boolean {
    return this.#terminal !== undefined || this.#state.kind === 'path-stopped' || cancelled
  }

  #settleLifecycleCancellation(owner: PeerAttemptCancellationOwner): void {
    if (owner === 'runtime-stop' || owner === 'generation-replaced') {
      if (this.#terminal === undefined) {
        // Cancellation carries control ownership, not ProtocolSession authority.
        // A runtime terminal must arrive through sessionTerminated's sealed snapshot.
        this.#stopPath('local-contract')
      } else {
        this.#stopSession(this.#terminal)
      }
      return
    }
    if (owner === 'last-activation') {
      this.#settleOwnerCancellation()
      return
    }
    this.#stopPath('local-contract')
  }

  #settleOwnerCancellation(): void {
    if (this.#terminal !== undefined) {
      this.#stopSession(this.#terminal)
    } else if (this.#currentLane !== undefined) {
      this.#setState({ kind: 'admitted', lane: this.#currentLane })
    } else if (this.#state.kind !== 'path-stopped' && this.#state.kind !== 'session-exhausted') {
      this.#setState({ kind: 'idle' })
    }
  }

  #exhaust(exhaustion: RecoveryExhaustion, scheduleRearm: boolean, waveOrdinal?: number): void {
    if (exhaustion === 'session-attempt-budget' || exhaustion === 'session-elapsed-budget') {
      const reason = exhaustion
      this.#setState({ kind: 'session-exhausted', reason })
      this.#trace.emit(() => Object.freeze({ stage: 'session-budget-exhausted', reason }))
      this.#onUnavailable()
      if (scheduleRearm && !this.#hasActiveWave()) this.#rearmWhenAvailable()
      return
    }
    const reason = exhaustion
    this.#setState({ kind: 'quiescent', reason })
    this.#onUnavailable()
    this.#trace.emit(() => Object.freeze({
      stage: 'wave-quiesced',
      waveOrdinal: waveOrdinal ?? this.#waves.lastWaveOrdinal,
      reason,
    }))
    if (scheduleRearm && !this.#hasActiveWave()) this.#rearmWhenAvailable()
  }

  #rearmWhenAvailable(): void {
    if (this.#purpose === 'throughput' || this.#activationCount === 0 || this.#terminal !== undefined) return
    const now = this.#activity.now()
    const delay = this.#budget.nextAttemptDelay(now, PeerRecoveryWave.opportunityMilliseconds(this.#policy))
    this.#rearm.scheduleWait(this.#clock, now, delay, () => {
      if (this.#activationCount > 0 && (this.#state.kind === 'quiescent' || this.#state.kind === 'session-exhausted')) {
        this.#scheduleWave('activation', true)
      }
    })
  }

  #retainIdleLane(): void {
    this.#idleTimer?.abort()
    const timer = new AbortController()
    this.#idleTimer = timer
    this.#clock.sleep(PEER_BROWSE_RETENTION_MILLISECONDS, timer.signal).then(() => {
      if (!timer.signal.aborted && this.#activationCount === 0) this.#releaseIdleLane()
    }).catch(() => undefined)
  }

  #releaseIdleLane(): void {
    this.#idleTimer?.abort()
    const lane = this.#currentLane
    this.#currentLane = undefined
    if (lane !== undefined) this.#releaseLane?.(lane)
    if (this.#terminal === undefined && this.#state.kind === 'admitted') {
      this.#setState({ kind: 'idle' })
    }
  }

  #stopPath(reason: Extract<
    PeerFailureDecision,
    { readonly type: 'stop-path' }
  >['reason']): void {
    if (this.#state.kind === 'path-stopped' && this.#state.reason === reason) return
    this.#pendingWave = undefined
    this.#rearm.dispose()
    this.#setState({ kind: 'path-stopped', reason })
    this.#onUnavailable()
    this.#trace.emit(() => Object.freeze({ stage: 'path-stopped', reason }))
    this.#cancelWave('runtime-stop')
  }

  #stopSession(terminal: ProtocolSessionTerminalSnapshot): void {
    if (this.#state.kind === 'session-stopped' && this.#state.reason === terminal.code) return
    this.#pendingWave = undefined
    this.#rearm.dispose()
    this.#setState({ kind: 'session-stopped', reason: terminal.code })
    this.#trace.emit(() => Object.freeze({ stage: 'session-stopped', reason: terminal.code }))
  }

  #cancelWave(owner: PeerAttemptCancellationOwner): void {
    this.#activeWave?.cancel(owner)
  }

  #matchesCurrentLane(detachment: PeerLaneDetachment): boolean {
    return equalDiagnosticIdentities(detachment.protocolSessionId, this.#protocolSessionId) &&
      equalDiagnosticIdentities(detachment.peerPathId, this.#peerPathId) &&
      detachment.laneId === this.#currentLane?.laneId &&
      detachment.laneEpoch === this.#currentLane.laneEpoch
  }
}
