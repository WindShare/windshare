const MAX_SESSION_TIMER_MS = 2_147_483_647

export interface SessionExpiryTimerPort {
  setTimeout(callback: () => void, delayMs: number): number
  clearTimeout(handle: number | undefined): void
}

export interface SessionExpiryOptions {
  readonly isActiveSession: () => boolean
  readonly isGeneratingCodes: () => boolean
  readonly clearCredentials: () => void
  readonly expireSession: () => void
  readonly timer?: SessionExpiryTimerPort
}

const defaultTimer: SessionExpiryTimerPort = {
  setTimeout: (callback, delayMs) => Number(globalThis.setTimeout(callback, delayMs)),
  clearTimeout: handle => globalThis.clearTimeout(handle),
}

/**
 * Coordinates server-relative session TTL timers and 401 expiry signals while ensuring
 * an in-flight one-time code generation settles before teardown so a committed 201 payload
 * can be captured into preserved handoff instead of being aborted mid-flight.
 */
export class SessionExpiryCoordinator {
  private readonly options: SessionExpiryOptions
  private readonly timer: SessionExpiryTimerPort
  private timerHandle: number | undefined
  private deferred = false

  constructor(options: SessionExpiryOptions) {
    this.options = options
    this.timer = options.timer ?? defaultTimer
  }

  track(expiresInSeconds: number): void {
    this.deferred = false
    // Schedule from server-relative TTL rather than comparing server expiresAt against client Date.now().
    this.schedule(Math.max(0, Math.round(expiresInSeconds * 1000)))
  }

  cancel(): void {
    this.timer.clearTimeout(this.timerHandle)
    this.timerHandle = undefined
    this.deferred = false
  }

  notifyExpired(): void {
    if (!this.options.isActiveSession()) return
    if (this.options.isGeneratingCodes()) {
      this.timer.clearTimeout(this.timerHandle)
      this.timerHandle = undefined
      this.options.clearCredentials()
      this.deferred = true
      return
    }
    this.cancel()
    this.options.expireSession()
  }

  onGenerationSettled(): void {
    if (!this.deferred) return
    this.deferred = false
    if (!this.options.isActiveSession()) return
    this.options.expireSession()
  }

  private schedule(remainingMs: number): void {
    this.timer.clearTimeout(this.timerHandle)
    const delayMs = Math.min(MAX_SESSION_TIMER_MS, remainingMs)
    const nextRemainingMs = remainingMs - delayMs
    this.timerHandle = this.timer.setTimeout(() => {
      if (nextRemainingMs > 0) {
        this.schedule(nextRemainingMs)
        return
      }
      this.timerHandle = undefined
      this.notifyExpired()
    }, delayMs)
  }
}
