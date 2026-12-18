import { runInitialJoinAttempt, type InitialJoinAttempt } from './connection-attempt/initial'
import { defaultReconnectBackoff, systemReconnectClock, waitingReconnectBackoff, type ReconnectClock } from './recovery-clock'
import { isTerminalRecoveryFailure, latestRecoveryRetry, recoveryRetry } from './recovery-failure'
import type { RelayRecovery, RelayWaitContext } from './relay-selection/recovery'
import { RecoveryWake } from './recovery-wake'
import type { RecoveryObservation } from './recovery-observation'

const INITIAL_JOIN_WINDOW_MILLISECONDS = 30_000

export type InitialJoinMode = 'initial' | 'continuous'
export type InitialJoinReason = 'unreachable' | 'bandwidth'
export type InitialJoinState = RelayWaitContext & (
  | {
      readonly kind: 'connecting'
      readonly mode: InitialJoinMode
      readonly congestion?: 'bandwidth'
    }
  | {
      readonly kind: 'waiting'
      readonly mode: InitialJoinMode
      readonly reason: InitialJoinReason
      readonly nextAttemptAt: number
      readonly delayMilliseconds: number
      readonly cooldownUntil?: number
    }
  | {
      readonly kind: 'paused'
      readonly reason: InitialJoinReason
      readonly cooldownUntil?: number
    }
)
export type InitialJoinSleepOutcome = 'retry' | 'wake' | 'elapsed'
type JoinChoice = 'retry' | 'continue'

interface JoinFailure {
  readonly error: unknown
  readonly reason: InitialJoinReason
  readonly cooldownUntil?: number
  readonly waitReason?: RecoveryObservation['waitReason']
}

const UNAVAILABLE_MESSAGES = {
  bandwidth: 'The connection timed out while waiting for relay bandwidth.',
  unreachable: 'The connection timed out. The share may be temporarily unavailable or may have ended.',
} satisfies Record<InitialJoinReason, string>

export class InitialJoinUnavailableError extends Error {
  constructor(cause: unknown, reason: InitialJoinReason) {
    super(UNAVAILABLE_MESSAGES[reason], { cause })
    this.name = 'InitialJoinUnavailableError'
  }
}

/** The gateway keeps its capability while this control waits for an explicit extension. */
export class InitialJoinControl {
  #choose: ((choice: JoinChoice) => void) | undefined
  readonly #wake = new RecoveryWake()
  #explicit = false
  #sleepOutcome: Exclude<InitialJoinSleepOutcome, 'elapsed'> | undefined

  request(choice: JoinChoice): void {
    if (this.#choose !== undefined) {
      this.#choose(choice)
      return
    }
    // Releasing client backoff never cancels an in-flight handshake,
    // overrides a server cooldown, or extends the initial join window.
    if (choice === 'retry' && this.#wake.request()) {
      this.#explicit = true
      this.#sleepOutcome = 'retry'
    }
  }

  wake(): void {
    if (this.#wake.request()) {
      this.#sleepOutcome = 'wake'
    }
  }

  consumeExplicit(): boolean {
    const explicit = this.#explicit
    this.#explicit = false
    return explicit
  }

  async sleep(clock: ReconnectClock, milliseconds: number, signal: AbortSignal): Promise<InitialJoinSleepOutcome> {
    // Track this sleep's wake source separately from #explicit so a prior wait() choice cannot bleed into sleep().
    this.#sleepOutcome = undefined
    try {
      await this.#wake.sleep(clock, milliseconds, signal)
      return this.#sleepOutcome ?? 'elapsed'
    } finally {
      this.#sleepOutcome = undefined
    }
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
          this.#explicit = true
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
        await this.#ensureWindow()
        this.#publish({ kind: 'connecting', mode: this.#mode() })
        try { return await this.#connect() } catch (error) { await this.#recover(error) }
      }
    } finally {
      globalThis.removeEventListener?.('online', this.#networkAvailable)
    }
  }

  #mode(): InitialJoinMode {
    return this.#continuous ? 'continuous' : 'initial'
  }

  async #ensureWindow(): Promise<void> {
    if (this.#continuous || this.#clock.now() < this.#deadline) return
    const failure = this.#failure
    const reason = failure?.reason ?? 'unreachable'
    const cooldownUntil = failure?.cooldownUntil
    if (this.#options.control === undefined) throw new InitialJoinUnavailableError(failure?.error, reason)
    const remaining = cooldownUntil === undefined ? 0 : Math.max(0, cooldownUntil - this.#clock.now())
    let waitReason: RecoveryObservation['waitReason']
    if (reason !== 'unreachable') waitReason = reason
    else if (remaining > 0) waitReason = failure?.waitReason
    this.#observe({
      transition: 'waiting', failure: failure?.error,
      ...(waitReason !== undefined && { waitReason }),
      ...(remaining > 0 && { delayMilliseconds: remaining }),
    })
    const choice = await this.#options.control.wait(
      this.#options.signal,
      () => {
        const activeCooldown = cooldownUntil !== undefined && cooldownUntil > this.#clock.now()
          ? cooldownUntil : undefined
        this.#publish({
          kind: 'paused',
          reason,
          ...(activeCooldown !== undefined && { cooldownUntil: activeCooldown }),
        })
      },
      // A retry click cannot bypass the node's cooldown deadline;
      // continuing to wait honors the remaining cooldown before dialing automatically.
      selected => selected === 'continue' || cooldownUntil === undefined || this.#clock.now() >= cooldownUntil,
    )
    this.#continuous = choice === 'continue'
    this.#deadline = this.#clock.now() + this.#window
    this.#attempt = 0
    this.#observe({ transition: 'retry_requested' })
    await this.#waitRemainingCooldown(failure)
    this.#failure = undefined
  }

  async #waitRemainingCooldown(failure: JoinFailure | undefined): Promise<void> {
    if (failure === undefined || failure.cooldownUntil === undefined) return
    const { cooldownUntil } = failure
    const wait = Math.max(0, cooldownUntil - this.#clock.now())
    if (wait <= 0) return
    this.#publish({
      kind: 'waiting',
      mode: this.#mode(),
      reason: failure.reason,
      nextAttemptAt: cooldownUntil,
      delayMilliseconds: wait,
      cooldownUntil,
    })
    this.#observe({
      transition: 'waiting', delayMilliseconds: wait, failure: failure.error,
      waitReason: failure.waitReason ?? 'server',
    })
    await this.#clock.sleep(wait, this.#options.signal)
  }

  async #connect(): Promise<T> {
    this.#attempt += 1
    const explicitRetry = this.#options.control?.consumeExplicit() ?? false
    this.#observe({ transition: 'attempt_started' })
    const connected = await runInitialJoinAttempt({
      deadline: this.#continuous ? Infinity : this.#deadline,
      parent: this.#options.signal, now: () => this.#clock.now(),
      explicitRetry,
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

  async #recover(error: unknown): Promise<void> {
    this.#options.signal.throwIfAborted()
    this.#observe({ transition: 'attempt_failed', failure: error })
    if (isTerminalRecoveryFailure(error)) {
      this.#observe({ transition: 'terminal', failure: error })
      throw error
    }
    const now = this.#clock.now()
    const retry = latestRecoveryRetry(this.#options.relayRecovery?.nextRetry(), recoveryRetry(error, now))
    const reason: InitialJoinReason = retry?.reason === 'bandwidth' ? 'bandwidth' : 'unreachable'
    const required = Math.max(0, (retry?.retryAt ?? now) - now)
    const cooldownUntil = required > 0 ? now + required : undefined
    const waitReason = retry?.reason ?? 'backoff'
    this.#failure = {
      error, reason, waitReason,
      ...(cooldownUntil !== undefined && { cooldownUntil }),
    }
    const delay = this.#continuous ? waitingReconnectBackoff() : defaultReconnectBackoff(this.#attempt - 1)
    const wait = Math.max(required, delay)
    const nextAttemptAt = now + wait
    // If the next scheduled retry (mandatory cooldown or backoff) outlives the initial
    // window, pausing immediately avoids sleeping or advertising a retry countdown
    // with no automatic attempt ahead.
    if (!this.#continuous && nextAttemptAt >= this.#deadline) {
      this.#deadline = now
      return
    }
    this.#publish({
      kind: 'waiting',
      mode: this.#mode(),
      reason,
      nextAttemptAt,
      delayMilliseconds: wait,
      ...(cooldownUntil !== undefined && { cooldownUntil }),
    })
    this.#observe({ transition: 'waiting', delayMilliseconds: wait, failure: error, waitReason })
    await this.#sleep(required, nextAttemptAt)
  }

  async #sleep(required: number, nextAttemptAt: number): Promise<void> {
    const { control, signal } = this.#options
    // A retry click or online transition cannot bypass the node's cooldown deadline.
    if (required > 0) await this.#clock.sleep(required, signal)
    const remaining = Math.max(0, nextAttemptAt - this.#clock.now())
    if (remaining <= 0) return
    if (control === undefined) await this.#wake.sleep(this.#clock, remaining, signal)
    else if (await control.sleep(this.#clock, remaining, signal) === 'retry') {
      this.#observe({ transition: 'retry_requested' })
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
