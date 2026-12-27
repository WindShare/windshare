import type { FileGeometry } from '../content/geometry'
import type { TransferOutputCapabilities } from './output-port'

// Keep at most one successor per writer and bound sender pressure independently
// of any future increase in filesystem parallelism.
const MAX_PREPARING_FILES = 4

type Release = () => void

class FileSlots {
  readonly limit: number
  readonly #signal: AbortSignal
  readonly #waiting = new Set<() => void>()
  #used = 0
  #peak = 0
  #waits = 0

  constructor(limit: number, signal: AbortSignal) {
    this.limit = limit
    this.#signal = signal
  }

  get peak(): number { return this.#peak }
  get waits(): number { return this.#waits }

  async take(): Promise<Release> {
    const signal = this.#signal
    signal.throwIfAborted()
    if (this.#used < this.limit) {
      this.#used += 1
      this.#peak = Math.max(this.#peak, this.#used)
    } else {
      this.#waits += 1
      await new Promise<void>((resolve, reject) => {
        const wake = () => {
          signal.removeEventListener('abort', cancel)
          resolve()
        }
        const cancel = () => {
          this.#waiting.delete(wake)
          reject(signal.reason)
        }
        this.#waiting.add(wake)
        signal.addEventListener('abort', cancel, { once: true })
      })
    }
    return this.#release
  }

  readonly #release = () => {
    // Hand the reservation directly to the oldest waiter so a retry cannot jump the queue.
    const next = this.#waiting.values().next().value
    if (next === undefined) this.#used -= 1
    else {
      this.#waiting.delete(next)
      next()
    }
  }
}

/** Each retry acquires both stages afresh, always in preparation → writer order. */
export class FileAdmission {
  readonly #writers: FileSlots
  #releasePreparation: Release | undefined
  #releaseWriter: Release | undefined

  constructor(writers: FileSlots, releasePreparation: Release) {
    this.#writers = writers
    this.#releasePreparation = releasePreparation
  }

  async beginOutput(geometry: FileGeometry): Promise<void> {
    this.#releaseWriter = await this.#writers.take()
    // A single reply can overlap the next open. Streaming files keep their
    // preparation slots so long reads cannot strand a queue of unused leases.
    if (geometry.blockCount <= 1n) this.finishPreparation()
  }

  finishPreparation(): void {
    this.#releasePreparation?.()
    this.#releasePreparation = undefined
  }

  finishOutput(): void {
    this.#releaseWriter?.()
    this.#releaseWriter = undefined
  }
}

export class FilePipeline {
  readonly #files: FileSlots
  readonly #preparing: FileSlots
  readonly #writers: FileSlots
  readonly #active = new Set<Promise<void>>()

  constructor(output: TransferOutputCapabilities, signal: AbortSignal) {
    const writers = Math.max(1, output.maxConcurrentFiles)
    const preparing = Math.min(writers, MAX_PREPARING_FILES)
    this.#preparing = new FileSlots(preparing, signal)
    this.#writers = new FileSlots(writers, signal)
    // Retiring leases and retrying files still count against the discovery
    // window. Preserve the original window for all-or-nothing outputs.
    this.#files = new FileSlots(output.partialOutput ? writers + preparing : writers, signal)
  }

  async schedule(run: () => Promise<void>): Promise<void> {
    const release = await this.#files.take()
    const task = Promise.resolve().then(run).finally(() => {
      this.#active.delete(task)
      release()
    })
    this.#active.add(task)
  }

  async prepare(): Promise<FileAdmission> {
    return new FileAdmission(this.#writers, await this.#preparing.take())
  }

  async drain(): Promise<void> {
    await Promise.allSettled(this.#active)
  }

  get stats() {
    return {
      preparationLimit: this.#preparing.limit, writerLimit: this.#writers.limit,
      peakPreparing: this.#preparing.peak, peakWriters: this.#writers.peak,
      preparationWaits: this.#preparing.waits, writerWaits: this.#writers.waits,
    }
  }
}
