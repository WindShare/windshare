import { runAbortableConnection } from './connection-attempt/lifetime'
import type { RecoveryAttempt } from './recovery-wait'

const RECOVERY_ATTEMPT_CAPACITY = 8
const RECOVERY_TIME_CAPACITY_MILLISECONDS = 180_000
const RECOVERY_REFILL_MILLISECONDS = 600_000
const RECOVERY_ATTEMPT_MILLISECONDS = 45_000

export class GenerationRecoveryExhaustedError extends Error {
  constructor() {
    super('Connection recovery capacity is exhausted; waiting to retry')
    this.name = 'GenerationRecoveryExhaustedError'
  }
}

interface RecoveryReservation {
  readonly milliseconds: number
  finish(completedAt: number): void
}

/** One joined share borrows this ledger across session generations; relay handshakes spend no ICE tokens. */
export class GenerationRecoveryBudget {
  #attempts = RECOVERY_ATTEMPT_CAPACITY
  #milliseconds = RECOVERY_TIME_CAPACITY_MILLISECONDS
  #updatedAt: number | undefined

  canRecheck(now: number): boolean {
    // An optional probe must leave a full attempt for the scheduled reconnect,
    // even if the probe never replies and spends its entire time allowance.
    this.#refill(now)
    return this.#attempts >= 2 && this.#milliseconds >= 2 * RECOVERY_ATTEMPT_MILLISECONDS
  }

  reserve(now: number, attempt: RecoveryAttempt = { intent: 'automatic' }): RecoveryReservation {
    // Admission and retry timing must agree: a new handshake needs its full
    // deadline, even when the previous connection failed almost immediately.
    if (this.nextCapacityMilliseconds(now) > 0 || (attempt.resumeAt !== undefined && !this.canRecheck(now))) {
      throw new GenerationRecoveryExhaustedError()
    }
    const milliseconds = attempt.resumeAt === undefined ? RECOVERY_ATTEMPT_MILLISECONDS
      : Math.min(RECOVERY_ATTEMPT_MILLISECONDS, Math.max(0, attempt.resumeAt - now))
    this.#attempts -= 1
    this.#milliseconds -= RECOVERY_ATTEMPT_MILLISECONDS
    let finished = false
    return { milliseconds, finish: (completedAt) => {
      if (finished) return
      finished = true
      this.#refill(completedAt)
      this.#milliseconds = Math.min(RECOVERY_TIME_CAPACITY_MILLISECONDS,
        this.#milliseconds + Math.max(0, RECOVERY_ATTEMPT_MILLISECONDS - (completedAt - now)))
    } }
  }

  nextCapacityMilliseconds(now: number): number {
    this.#refill(now)
    return Math.ceil(Math.max(0,
      (1 - this.#attempts) * RECOVERY_REFILL_MILLISECONDS / RECOVERY_ATTEMPT_CAPACITY,
      (RECOVERY_ATTEMPT_MILLISECONDS - this.#milliseconds) *
        RECOVERY_REFILL_MILLISECONDS / RECOVERY_TIME_CAPACITY_MILLISECONDS))
  }

  #refill(now: number): void {
    if (!Number.isFinite(now) || (this.#updatedAt !== undefined && now < this.#updatedAt)) {
      throw new RangeError('Generation recovery clock must be monotonic')
    }
    const elapsed = this.#updatedAt === undefined ? 0 : now - this.#updatedAt
    this.#updatedAt = now
    this.#attempts = Math.min(RECOVERY_ATTEMPT_CAPACITY,
      this.#attempts + elapsed * RECOVERY_ATTEMPT_CAPACITY / RECOVERY_REFILL_MILLISECONDS)
    this.#milliseconds = Math.min(RECOVERY_TIME_CAPACITY_MILLISECONDS,
      this.#milliseconds + elapsed * RECOVERY_TIME_CAPACITY_MILLISECONDS / RECOVERY_REFILL_MILLISECONDS)
  }
}

export async function runGenerationRecovery<T>(options: {
  readonly reservation: RecoveryReservation
  readonly parent: AbortSignal
  readonly now: () => number
  readonly connect: (signal: AbortSignal) => Promise<T>
  readonly close: (value: T) => Promise<void>
}): Promise<T> {
  const controller = new AbortController()
  const abort = () => controller.abort(options.parent.reason)
  options.parent.addEventListener('abort', abort, { once: true })
  const timer = setTimeout(() => controller.abort(new Error('Connection recovery attempt timed out')),
    options.reservation.milliseconds)
  if (options.parent.aborted) abort()
  try {
    return await runAbortableConnection(controller.signal, () => options.connect(controller.signal), options.close)
  } finally {
    clearTimeout(timer)
    options.parent.removeEventListener('abort', abort)
    options.reservation.finish(options.now())
  }
}
