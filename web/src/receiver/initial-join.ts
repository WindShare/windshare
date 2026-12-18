import { runInitialJoinAttempt, type InitialJoinAttempt } from './connection-attempt/initial'
import { defaultReconnectBackoff, systemReconnectClock, waitingReconnectBackoff, type ReconnectClock } from './recovery-clock'
import { isTerminalRecoveryFailure, type RecoveryRetryReason } from './recovery-failure'
import { relayRetrySchedule, type RelayAttemptIntent, type RelayRecovery, type RelayWaitContext } from './relay-selection/recovery'
import { manualRetry, type RecoveryAttempt } from './recovery-wait'
import { RecoveryWake, type RecoveryWakeOutcome } from './recovery-wake'
import type { RecoveryObservation } from './recovery-observation'

const INITIAL_JOIN_WINDOW_MILLISECONDS = 30_000

export type InitialJoinMode = 'initial' | 'continuous'
type InitialJoinWaitReason = RecoveryRetryReason | 'unreachable'
type InitialJoinPauseReason = InitialJoinWaitReason | 'timeout'
export type InitialJoinState = RelayWaitContext & (
  | {
      readonly kind: 'connecting'
      readonly mode: InitialJoinMode
      readonly congestion?: 'bandwidth'
    }
  | {
      readonly kind: 'waiting'
      readonly mode: InitialJoinMode
      readonly reason: InitialJoinWaitReason
      readonly nextAttemptAt: number
      readonly delayMilliseconds: number
      readonly cooldownUntil?: number
    }
  | {
      readonly kind: 'paused'
      readonly reason: InitialJoinPauseReason
      readonly cooldownUntil?: number
    }
)
type JoinAttempt = RecoveryAttempt<RelayAttemptIntent>
type JoinChoice = Exclude<RelayAttemptIntent, 'automatic'>

interface JoinFailure {
  readonly error: unknown
  readonly reason: InitialJoinWaitReason
  readonly automaticAt: number
  readonly manualAt: number
}

const UNAVAILABLE_MESSAGES = {
  bandwidth: 'Relay bandwidth is busy.',
  server: 'The relay asked us to retry later.',
  timeout: 'The connection timed out.',
  share_not_ready: 'The share is not ready yet.',
  unreachable: 'The connection is temporarily unavailable.',
} satisfies Record<InitialJoinPauseReason, string>

export class InitialJoinUnavailableError extends Error {
  constructor(cause: unknown, reason: InitialJoinPauseReason) {
    super(UNAVAILABLE_MESSAGES[reason], { cause })
    this.name = 'InitialJoinUnavailableError'
  }
}

/** The gateway keeps its capability while this control waits for an explicit extension. */
export class InitialJoinControl {
  #choose: ((choice: JoinChoice) => void) | undefined
  readonly #wake = new RecoveryWake()

  request(choice: JoinChoice): void {
    if (this.#choose !== undefined) {
      this.#choose(choice)
      return
    }
    // Releasing client backoff never cancels an in-flight handshake,
    // overrides a server cooldown, or extends the initial join window.
    if (choice === 'retry') this.#wake.request('retry')
  }

  wake(): void {
    this.#wake.request()
  }

  sleep(clock: ReconnectClock, milliseconds: number, signal: AbortSignal): Promise<RecoveryWakeOutcome> {
    return this.#wake.sleep(clock, milliseconds, signal)
  }

  async wait(
    signal: AbortSignal,
    publish: () => void,
    accept: (choice: JoinChoice) => boolean = () => true,
  ): Promise<JoinChoice> {
    signal.throwIfAborted()
    let abort!: () => void
    try {
      return await new Promise<JoinChoice>((resolve, reject) => {
        this.#choose = choice => {
          if (!accept(choice)) return
          resolve(choice)
        }
        abort = () => reject(signal.reason)
        signal.addEventListener('abort', abort, { once: true })
        publish()
      })
    } finally {
      this.#choose = undefined
      signal.removeEventListener('abort', abort)
    }
  }
}

export interface InitialJoinOptions {
  readonly clock?: ReconnectClock
  readonly windowMilliseconds?: number
  readonly control?: InitialJoinControl
  readonly onState?: (state: InitialJoinState) => void
  readonly observe?: (observation: RecoveryObservation) => void
}

interface InitialJoinAttemptOptions<T> extends InitialJoinOptions {
  readonly signal: AbortSignal
  readonly relayRecovery?: Pick<RelayRecovery, 'nextRetry' | 'recordFailure' | 'waitContext'>
  readonly connect: (attempt: InitialJoinAttempt) => Promise<T>
  readonly close: (value: T) => Promise<void>
}

export async function runInitialJoin<T>(options: InitialJoinAttemptOptions<T>): Promise<T> {
  return new InitialJoinRecovery(options).run()
}

class InitialJoinRecovery<T> {
  readonly #options: InitialJoinAttemptOptions<T>
  readonly #clock: ReconnectClock
  readonly #window: number
  readonly #wake = new RecoveryWake()
  readonly #networkAvailable = () => {
    if (this.#options.control !== undefined) this.#options.control.wake()
    else this.#wake.request()
  }
  #deadline: number
  #continuous = false
  #nextAttempt: JoinAttempt = { intent: 'automatic' }
  #attempt = 0
  #failure: JoinFailure | undefined

  constructor(options: InitialJoinAttemptOptions<T>) {
    this.#options = options
    this.#clock = options.clock ?? systemReconnectClock
    this.#window = options.windowMilliseconds ?? INITIAL_JOIN_WINDOW_MILLISECONDS
    if (!Number.isFinite(this.#window) || this.#window <= 0) throw new RangeError('Initial join window must be positive')
    this.#deadline = this.#clock.now() + this.#window
  }

  async run(): Promise<T> {
    globalThis.addEventListener?.('online', this.#networkAvailable)
    try {
      while (true) {
        this.#options.signal.throwIfAborted()
        if (!this.#continuous && this.#clock.now() >= this.#deadline) await this.#pause()
        const attempt = this.#nextAttempt
        this.#nextAttempt = { intent: 'automatic' }
        this.#publish({ kind: 'connecting', mode: this.#mode() })
        try { return await this.#connect(attempt) } catch (error) { await this.#recover(error, attempt) }
      }
    } finally {
      globalThis.removeEventListener?.('online', this.#networkAvailable)
    }
  }

  #mode(): InitialJoinMode {
    return this.#continuous ? 'continuous' : 'initial'
  }

  async #pause(): Promise<void> {
    const failure = this.#failure
    const now = this.#clock.now()
    // A throttled tab can wake after both the relay cooldown and the join deadline.
    // Only a still-active relay constraint takes precedence over an elapsed window.
    const reason = failure !== undefined && (now < this.#deadline || failure.automaticAt > now)
      ? failure.reason : 'timeout'
    const { control, signal } = this.#options
    const remaining = (failure?.manualAt ?? 0) - now
    this.#observe({
      transition: 'paused', pauseReason: reason, failure: failure?.error,
      ...(remaining > 0 && { delayMilliseconds: remaining }),
    })
    if (control === undefined) throw new InitialJoinUnavailableError(failure?.error, reason)
    const choice = await control.wait(
      signal,
      () => this.#publish({ kind: 'paused', reason, ...this.#manualCooldown(failure) }),
      selected => selected === 'continue' || this.#clock.now() >= (failure?.manualAt ?? 0),
    )
    this.#nextAttempt = { intent: choice }
    this.#continuous = choice === 'continue'
    this.#deadline = this.#clock.now() + this.#window
    this.#attempt = 0
    this.#observe({ transition: 'retry_requested' })
    if (choice === 'continue' && failure !== undefined && failure.automaticAt > this.#clock.now()) {
      await this.#wait(failure, failure.automaticAt)
    }
    this.#failure = undefined
  }

  #manualCooldown(failure: JoinFailure | undefined): { cooldownUntil?: number } {
    return failure !== undefined && failure.manualAt > this.#clock.now() ? { cooldownUntil: failure.manualAt } : {}
  }

  async #connect({ intent, resumeAt }: JoinAttempt): Promise<T> {
    this.#attempt += 1
    this.#observe({ transition: 'attempt_started' })
    const connected = await runInitialJoinAttempt({
      deadline: resumeAt ?? (this.#continuous ? Infinity : this.#deadline),
      parent: this.#options.signal, now: () => this.#clock.now(),
      intent,
      connect: this.#options.connect, close: this.#options.close,
      onRelayFailure: (base, failure) => this.#options.relayRecovery?.recordFailure(base, failure),
      onBandwidthWait: milliseconds => {
        this.#publish({ kind: 'connecting', mode: this.#mode(), congestion: 'bandwidth' })
        this.#observe({ transition: 'waiting', waitReason: 'bandwidth', delayMilliseconds: milliseconds })
      },
    })
    this.#observe({ transition: 'connected' })
    return connected
  }

  async #recover(error: unknown, attempt: JoinAttempt): Promise<void> {
    this.#options.signal.throwIfAborted()
    this.#observe({ transition: 'attempt_failed', failure: error })
    if (isTerminalRecoveryFailure(error)) {
      this.#observe({ transition: 'terminal', failure: error })
      throw error
    }
    const now = this.#clock.now()
    const { automatic, manual } = relayRetrySchedule(this.#options.relayRecovery, error, now)
    const failure: JoinFailure = {
      error, reason: automatic?.reason ?? 'unreachable',
      automaticAt: automatic?.retryAt ?? now, manualAt: manual?.retryAt ?? now,
    }
    this.#failure = failure
    const backoffUntil = attempt.resumeAt ??
      now + (this.#continuous ? waitingReconnectBackoff() : defaultReconnectBackoff(this.#attempt - 1))
    const nextAttemptAt = Math.max(failure.automaticAt, backoffUntil)
    // No retry countdown if the next dial cannot fit inside this window.
    if (!this.#continuous && nextAttemptAt >= this.#deadline) return this.#pause()
    if (nextAttemptAt > now) await this.#wait(failure, nextAttemptAt)
  }

  async #wait(failure: JoinFailure, nextAttemptAt: number): Promise<void> {
    const { control, signal } = this.#options
    const delayMilliseconds = nextAttemptAt - this.#clock.now()
    const cooldown = this.#manualCooldown(failure)
    const wait = this.#sleep(failure, nextAttemptAt, control, signal)
    this.#publish({
      kind: 'waiting', mode: this.#mode(), reason: failure.reason, nextAttemptAt,
      delayMilliseconds, ...cooldown,
    })
    this.#observe({
      transition: 'waiting', delayMilliseconds, failure: failure.error,
      waitReason: failure.reason === 'unreachable' ? 'backoff' : failure.reason,
    })
    await wait
  }

  async #sleep(failure: JoinFailure, nextAttemptAt: number, control: InitialJoinControl | undefined, signal: AbortSignal): Promise<void> {
    const mandatory = failure.manualAt - this.#clock.now()
    if (mandatory > 0) await this.#clock.sleep(mandatory, signal)
    // An online event only wakes local backoff. A click can additionally
    // recheck a stopped sibling while other relays are cooling down.
    while (this.#clock.now() < nextAttemptAt) {
      const remaining = nextAttemptAt - this.#clock.now()
      if (control === undefined) {
        const floor = failure.automaticAt - this.#clock.now()
        if (floor > 0) await this.#clock.sleep(floor, signal)
        else {
          await this.#wake.sleep(this.#clock, remaining, signal)
          return
        }
      } else {
        const outcome = await control.sleep(this.#clock, remaining, signal)
        if (outcome === 'retry') {
          this.#nextAttempt = manualRetry(this.#clock.now(), failure.automaticAt, nextAttemptAt)
          this.#observe({ transition: 'retry_requested' })
          return
        }
        if (outcome === 'elapsed' || this.#clock.now() >= failure.automaticAt) return
      }
    }
  }

  #publish(state: InitialJoinState): void {
    try {
      this.#options.onState?.({ ...state, ...this.#options.relayRecovery?.waitContext })
    } catch { /* Presentation cannot own connection recovery. */ }
  }

  #observe(value: Omit<RecoveryObservation, 'attempt' | 'phase'>): void {
    try {
      this.#options.observe?.({ attempt: this.#attempt, phase: this.#continuous ? 'waiting' : 'initial', ...value })
    } catch { /* Passive. */ }
  }
}
