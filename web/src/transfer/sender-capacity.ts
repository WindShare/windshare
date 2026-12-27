const MAX_CAPACITY_WAIT_MS = 60_000

/** One budget per transfer. A usable reservation suspends charging while the
 * network or output owns the work. Only new content or a commit earns a reset. */
export class SenderCapacityWait {
  readonly #notify: () => void
  #active: { since: number; files: number; probes: number } | undefined
  #spentMs = 0
  #totalMs = 0
  #pastProbes = 0

  constructor(notify: () => void = () => {}) {
    this.#notify = notify
  }

  get deadline(): number {
    return this.#active === undefined ? Infinity : this.#active.since + (MAX_CAPACITY_WAIT_MS - this.#spentMs)
  }

  get probed(): boolean {
    return (this.#active?.probes ?? 0) > 0
  }

  observeBlockedFiles(files: number, now: number): void {
    if ((this.#active?.files ?? 0) === files) return
    if (!this.#active) {
      this.#active = { since: now, files, probes: 0 }
    } else if (files === 0) {
      const elapsed = this.#elapsed(now)
      this.#totalMs += elapsed
      this.#spentMs += elapsed
      this.#pastProbes += this.#active.probes
      this.#active = undefined
    } else {
      this.#active.files = files
    }
    this.#notify()
  }

  recordProgress(): void {
    this.#spentMs = 0
  }

  recordProbe(): void {
    if (!this.#active) return
    this.#active.probes += 1
    this.#notify()
  }

  get progress() {
    return {
      capacityWaitingFiles: this.#active?.files ?? 0,
      capacityWaitVisible: this.#active !== undefined,
      capacityWaitAttempts: this.#pastProbes + (this.#active?.probes ?? 0),
      capacityAccumulatedWaitMilliseconds: Math.floor(this.#totalMs +
        (this.#active === undefined ? 0 : this.#elapsed(performance.now()))),
    }
  }

  #elapsed(now: number): number {
    return this.#active === undefined ? 0 : Math.min(now, this.deadline) - this.#active.since
  }
}
