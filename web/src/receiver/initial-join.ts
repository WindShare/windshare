import { runInitialJoinAttempt, type InitialJoinAttempt } from './connection-attempt/initial'
import { defaultReconnectBackoff, systemReconnectClock, waitingReconnectBackoff, type ReconnectClock } from './recovery-clock'
import { isTerminalRecoveryFailure, latestRecoveryRetry, recoveryRetry } from './recovery-failure'
import type { RelayRecovery } from './relay-selection/recovery'
import { RecoveryWake } from './recovery-wake'
import type { RecoveryObservation } from './recovery-observation'

const INITIAL_JOIN_WINDOW_MILLISECONDS = 30_000
const VISIBLE_RETRY_WAIT_MILLISECONDS = 1_000

type JoinPauseReason = 'unreachable' | 'bandwidth'
export type InitialJoinState =
  | { readonly kind: 'connecting'; readonly attempt: number }
  | {
      readonly kind: 'waiting'
      readonly reason: 'sender' | 'bandwidth' | 'retrying'
      readonly attempt: number
      readonly retryAt?: number
      readonly cooldownUntil?: number
    }
  | {
      readonly kind: 'paused'
      readonly reason: JoinPauseReason
      readonly attempt: number
      readonly retryAt?: number
    }
type JoinChoice = 'retry' | 'continue'

class ManualRetryInterrupt extends Error {
  constructor() {
    super('Initial join attempt interrupted for explicit retry')
    this.name = 'ManualRetryInterrupt'
  }
}

interface JoinFailure {
  readonly error: unknown
  readonly reason: JoinPauseReason
  readonly retryAt?: number
  readonly waitReason?: RecoveryObservation['waitReason']
}

const UNAVAILABLE_MESSAGES = {
  bandwidth: 'The connection timed out while waiting for relay bandwidth.',
  unreachable: 'The sender is temporarily unreachable. Retry or continue waiting; the link may still be valid.',
} satisfies Record<JoinPauseReason, string>

export class InitialJoinUnavailableError extends Error {
  constructor(cause: unknown, reason: JoinPauseReason) {
    super(UNAVAILABLE_MESSAGES[reason], { cause })
    this.name = 'InitialJoinUnavailableError'
  }
}

/** The gateway keeps its capability while this control waits for an explicit extension. */
export class InitialJoinControl {
  #choose: ((choice: JoinChoice) => void) | undefined
  #interruptAttempt: (() => void) | undefined
  readonly #wake = new RecoveryWake()
  #explicit = false
  #resetWindow = false

  request(choice: JoinChoice): void {
    if (this.#choose !== undefined) {
      this.#choose(choice)
      return
    }
    this.#explicit = true
    if (choice === 'retry') {
      this.#resetWindow = true
      if (this.#interruptAttempt !== undefined) {
        this.#interruptAttempt()
        return
      }
    }
    this.#wake.request()
  }

  wake(): void {
    this.#wake.request()
  }

  consumeExplicit(): boolean {
    const explicit = this.#explicit
    this.#explicit = false
    return explicit
  }

  consumeWindowReset(): boolean {
    const reset = this.#resetWindow
    this.#resetWindow = false
    return reset
  }

  bindAttempt(interrupt: () => void): () => void {
    this.#interruptAttempt = interrupt
    return () => {
      if (this.#interruptAttempt === interrupt) this.#interruptAttempt = undefined
    }
  }

  sleep(clock: ReconnectClock, milliseconds: number, signal: AbortSignal): Promise<void> {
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
  readonly relayRecovery?: Pick<RelayRecovery, 'nextRetry' | 'recordFailure'>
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
        this.#applyManualRetryWindowReset()
        await this.#ensureWindow()
        const nextAttempt = this.#attempt + 1
        this.#publish(this.#continuous
          ? { kind: 'waiting', reason: 'sender', attempt: nextAttempt }
          : { kind: 'connecting', attempt: nextAttempt })
        try { return await this.#connect() } catch (error) {
          if (error instanceof ManualRetryInterrupt && !this.#options.signal.aborted) continue
          await this.#recover(error)
        }
      }
    } finally {
      globalThis.removeEventListener?.('online', this.#networkAvailable)
    }
  }

  #applyManualRetryWindowReset(): void {
    if (!this.#options.control?.consumeWindowReset()) return
    this.#deadline = this.#clock.now() + this.#window
    this.#observe({ transition: 'retry_requested' })
  }

  async #ensureWindow(): Promise<void> {
    if (this.#continuous || this.#clock.now() < this.#deadline) return
    const failure = this.#failure
    const reason = failure?.reason ?? 'unreachable'
    const retryAt = failure?.retryAt
    if (this.#options.control === undefined) throw new InitialJoinUnavailableError(failure?.error, reason)
    const remaining = retryAt === undefined ? 0 : Math.max(0, retryAt - this.#clock.now())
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
        const activeRetryAt = retryAt !== undefined && retryAt > this.#clock.now() ? retryAt : undefined
        this.#publish({
          kind: 'paused',
          reason,
          attempt: this.#attempt,
          ...(activeRetryAt !== undefined && { retryAt: activeRetryAt }),
        })
      },
      // A retry click cannot bypass the node's cooldown deadline;
      // continuing to wait honors the remaining cooldown before dialing automatically.
      selected => selected === 'continue' || retryAt === undefined || this.#clock.now() >= retryAt,
    )
    this.#continuous = choice === 'continue'
    this.#deadline = this.#clock.now() + this.#window
    this.#attempt = 0
    this.#observe({ transition: 'retry_requested' })
    await this.#waitRemainingCooldown(failure)
    this.#failure = undefined
  }

  async #waitRemainingCooldown(failure: JoinFailure | undefined): Promise<void> {
    if (failure === undefined || failure.retryAt === undefined) return
    const { retryAt } = failure
    const wait = Math.max(0, retryAt - this.#clock.now())
    if (wait <= 0) return
    const reason = failure.reason === 'unreachable' ? 'sender' : failure.reason
    this.#publish({ kind: 'waiting', reason, attempt: this.#attempt, retryAt, cooldownUntil: retryAt })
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
    const manualInterrupt = new AbortController()
    const attemptSignal = this.#options.control === undefined
      ? this.#options.signal
      : AbortSignal.any([this.#options.signal, manualInterrupt.signal])
    const unbind = this.#options.control?.bindAttempt(() => {
      if (!manualInterrupt.signal.aborted) manualInterrupt.abort(new ManualRetryInterrupt())
    })
    try {
      const connected = await runInitialJoinAttempt({
        deadline: this.#continuous ? Infinity : this.#deadline,
        parent: attemptSignal, now: () => this.#clock.now(),
        explicitRetry,
        connect: this.#options.connect, close: this.#options.close,
        onRelayFailure: (base, failure) => this.#options.relayRecovery?.recordFailure(base, failure),
        onBandwidthWait: milliseconds => {
          this.#publish({ kind: 'waiting', reason: 'bandwidth', attempt: this.#attempt })
          this.#observe({ transition: 'waiting', waitReason: 'bandwidth', delayMilliseconds: milliseconds })
        },
      })
      this.#observe({ transition: 'connected' })
      return connected
    } finally {
      unbind?.()
    }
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
    const reason = retry?.reason === 'bandwidth' ? 'bandwidth' : 'unreachable'
    const required = Math.max(0, (retry?.retryAt ?? now) - now)
    const requiredUntil = required > 0 ? now + required : undefined
    const waitReason = retry?.reason ?? 'backoff'
    this.#failure = {
      error, reason, waitReason,
      ...(requiredUntil !== undefined && { retryAt: requiredUntil }),
    }
    // If a mandatory cooldown outlives the initial window, pausing immediately
    // avoids sleeping with no further automatic attempt ahead.
    if (!this.#continuous && requiredUntil !== undefined && requiredUntil >= this.#deadline) {
      this.#deadline = now
      return
    }
    const delay = this.#continuous ? waitingReconnectBackoff() : defaultReconnectBackoff(this.#attempt - 1)
    const backoff = this.#continuous ? delay : Math.max(0, Math.min(delay, this.#deadline - now))
    const wait = Math.max(required, backoff)
    const retryAt = now + wait
    this.#publishWaiting(reason, retryAt, wait, requiredUntil)
    this.#observe({ transition: 'waiting', delayMilliseconds: wait, failure: error, waitReason })
    await this.#sleep(required, retryAt)
  }

  #publishWaiting(reason: JoinPauseReason, retryAt: number, wait: number, cooldownUntil: number | undefined): void {
    const cooldown = cooldownUntil === undefined ? {} : { cooldownUntil }
    if (reason !== 'unreachable') {
      this.#publish({ kind: 'waiting', reason, attempt: this.#attempt, retryAt, ...cooldown })
      return
    }
    if (this.#continuous) {
      this.#publish({ kind: 'waiting', reason: 'sender', attempt: this.#attempt, retryAt, ...cooldown })
      return
    }
    if (wait >= VISIBLE_RETRY_WAIT_MILLISECONDS || cooldownUntil !== undefined) {
      this.#publish({ kind: 'waiting', reason: 'retrying', attempt: this.#attempt, retryAt, ...cooldown })
    }
  }

  async #sleep(required: number, retryAt: number): Promise<void> {
    const { control, signal } = this.#options
    // A retry click or online transition cannot bypass the node's cooldown deadline.
    if (required > 0) await this.#clock.sleep(required, signal)
    const remaining = Math.max(0, retryAt - this.#clock.now())
    if (remaining <= 0) return
    if (control === undefined) await this.#wake.sleep(this.#clock, remaining, signal)
    else await control.sleep(this.#clock, remaining, signal)
  }

  #publish(state: InitialJoinState): void {
    try { this.#options.onState?.(state) } catch { /* Presentation cannot own connection recovery. */ }
  }

  #observe(value: Omit<RecoveryObservation, 'attempt' | 'phase'>): void {
    try {
      this.#options.observe?.({ attempt: this.#attempt, phase: this.#continuous ? 'waiting' : 'initial', ...value })
    } catch { /* Passive. */ }
  }
}
