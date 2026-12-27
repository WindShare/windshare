import type { OpenedRevision } from '../content/session-services'
import { RevisionQueue, type RevisionQueueOptions, type RevisionReservation } from './revision-queue'
import type { TransferOutputCapabilities } from './output-port'

// Keep at most one successor per writer and bound sender pressure independently
// of any future increase in filesystem parallelism.
const MAX_REVISION_WINDOW = 4

export type RetryPlacement = 'keep-window' | 'requeue'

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
  get full(): boolean { return this.#used >= this.limit }

  async take(): Promise<Release> {
    const signal = this.#signal
    signal.throwIfAborted()
    if (!this.full) {
      this.#used += 1
      this.#peak = Math.max(this.#peak, this.#used)
      return this.#release
    }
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
    return this.#release
  }

  readonly #release = () => {
    const next = this.#waiting.values().next().value
    if (next === undefined) this.#used -= 1
    else {
      this.#waiting.delete(next)
      next()
    }
  }
}

interface FileResources {
  readonly window: FileSlots
  readonly writers: FileSlots
  readonly revisions: RevisionQueue
  checkpointContinuations: number
}

export class FileAdmission {
  readonly #resources: FileResources
  #releaseWindow: Release | undefined
  #releaseWriter: Release | undefined
  #reservation: RevisionReservation | undefined
  #retirement: Promise<void> | undefined

  constructor(resources: FileResources) {
    this.#resources = resources
  }

  async prepare(): Promise<void> {
    this.#releaseWindow ??= await this.#resources.window.take()
  }

  async openForWrite(fileId: Uint8Array): Promise<OpenedRevision> {
    const { revisions, writers } = this.#resources
    this.#reservation = await revisions.open(fileId)
    this.#releaseWriter = await writers.take()
    const { revision } = this.#reservation
    // A single reply can overlap the next open. Streaming reads hold their
    // place so a long download cannot strand a queue of unused leases.
    if (revision.descriptor.geometry.blockCount <= 1n) this.yieldWindow()
    return revision
  }

  finishReading(): void {
    this.#retirement = this.#reservation?.retire().then(() => this.yieldWindow())
  }

  committed(): void {
    // Empty files and fully checkpointed files may commit without a new write.
    this.#resources.revisions.capacity.recordProgress()
  }

  async finishAttempt(): Promise<void> {
    // A shared read may still own the lease after local output is settled.
    this.#releaseWriter?.()
    this.#releaseWriter = undefined
    this.#reservation?.releaseDemand()
    await (this.#retirement ?? this.#reservation?.retire())
    this.#reservation = undefined
    this.#retirement = undefined
  }

  retry(placement: RetryPlacement): void {
    if (this.#releaseWindow === undefined) return
    if (placement === 'requeue') this.yieldWindow()
    else this.#resources.checkpointContinuations += 1
  }

  yieldWindow(): void {
    this.#releaseWindow?.()
    this.#releaseWindow = undefined
  }
}

export class FilePipeline {
  readonly #files: FileSlots
  readonly #resources: FileResources
  readonly #active = new Set<Promise<void>>()

  constructor(output: TransferOutputCapabilities, options: RevisionQueueOptions) {
    const { signal } = options
    const writers = Math.max(1, output.maxConcurrentFiles)
    const window = Math.min(writers, MAX_REVISION_WINDOW)
    this.#resources = {
      window: new FileSlots(window, signal),
      writers: new FileSlots(writers, signal),
      revisions: new RevisionQueue(writers, output.partialOutput ? window : 0, options),
      checkpointContinuations: 0,
    }
    // Retiring leases and retrying files still count against the discovery
    // window. Preserve the original window for all-or-nothing outputs.
    this.#files = new FileSlots(output.partialOutput ? writers + window : writers, signal)
  }

  async schedule(run: () => Promise<void>): Promise<void> {
    const release = await this.#files.take()
    const task = Promise.resolve().then(run).finally(() => {
      this.#active.delete(task)
      release()
    })
    this.#active.add(task)
  }

  forFile(): FileAdmission {
    return new FileAdmission(this.#resources)
  }

  async drain(): Promise<void> {
    await Promise.allSettled(this.#active)
  }

  get stats() {
    const { window, writers, revisions, checkpointContinuations } = this.#resources
    return {
      revisionWindow: window.limit, writerLimit: writers.limit,
      peakWriters: writers.peak, windowWaits: window.waits, writerWaits: writers.waits,
      checkpointContinuations, ...revisions.stats, ...revisions.capacity.progress,
    }
  }
}
