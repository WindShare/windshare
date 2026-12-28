import type { OpenedRevision } from '../content/session-services'
import { FileSlots, FileWriters, type WriterPermit } from './file-slots'
import { RevisionQueue, type RevisionQueueOptions, type RevisionReservation } from './revision-queue'
import type { TransferOutputCapabilities } from './output-port'

// Keep at most one successor per writer and bound sender pressure independently
// of any future increase in filesystem parallelism.
const MAX_REVISION_WINDOW = 4

export type RetryPlacement = 'keep-window' | 'requeue'

type Release = () => void

interface FileResources {
  readonly window: FileSlots
  readonly writers: FileWriters
  readonly revisions: RevisionQueue
  checkpointContinuations: number
}

export class FileAdmission {
  readonly #resources: FileResources
  #releaseWindow: Release | undefined
  #writer: WriterPermit | undefined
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
    const { revision } = this.#reservation
    this.#writer = await writers.take(revision.descriptor)
    // A single block can overlap the next open. Streaming reads hold their
    // place so a long download cannot strand a queue of unused leases.
    if (revision.descriptor.geometry.blockCount <= 1n) this.yieldWindow()
    return revision
  }

  finishReading(): void {
    this.#writer?.finishReading()
    this.#retirement = this.#reservation?.retire().then(() => this.yieldWindow())
  }

  committed(): void {
    // Empty files and fully checkpointed files may commit without a new write.
    this.#resources.revisions.capacity.recordProgress()
  }

  async finishAttempt(): Promise<void> {
    // A shared read may still own the lease after local output is settled.
    this.#writer?.release()
    this.#writer = undefined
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
    const writers = new FileWriters(output.maxConcurrentFiles, signal)
    const window = Math.min(writers.readerLimit, MAX_REVISION_WINDOW)
    // Retiring leases and retries still occupy the discovery window. An atomic
    // output cannot prepare a successor before the current writer succeeds.
    const depth = writers.writerLimit + (output.partialOutput ? window : 0)
    this.#files = new FileSlots(depth, signal)
    this.#resources = {
      window: new FileSlots(window, signal),
      writers,
      // Extra local publication capacity must not promote speculative opens
      // to ordinary sender demand. Count them through settlement as before.
      revisions: new RevisionQueue({ ...options, demandLimit: writers.readerLimit, maxDepth: depth }),
      checkpointContinuations: 0,
    }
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
      fileLimit: this.#files.limit, revisionWindow: window.limit, windowWaits: window.waits, ...writers.stats,
      checkpointContinuations, ...revisions.stats, ...revisions.capacity.progress,
    }
  }
}
