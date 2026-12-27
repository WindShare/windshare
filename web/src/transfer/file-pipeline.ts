import type { FileGeometry } from '../content/geometry'
import type { OpenedRevision, RevisionReader } from '../content/session-services'
import type { TransferOutputCapabilities } from './output-port'

// Keep at most one successor per writer and bound sender pressure independently
// of any future increase in filesystem parallelism.
const MAX_REVISION_WINDOW = 4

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
  get overbooked(): boolean { return this.#used > this.limit }

  protected claim(): Release {
    this.#used += 1
    this.#peak = Math.max(this.#peak, this.#used)
    return this.#release
  }

  async take(): Promise<Release> {
    const signal = this.#signal
    signal.throwIfAborted()
    if (!this.full) return this.claim()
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
    const next = this.overbooked ? undefined : this.#waiting.values().next().value
    if (next === undefined) this.#used -= 1
    else {
      this.#waiting.delete(next)
      next()
    }
  }
}

// Count outstanding opens as well as ready and writing files. A vacancy
// already covered by a slow OPEN is not demand for a speculative retry.
class WriterDemand extends FileSlots {
  #opening = 0
  peakOpening = 0
  lookaheadOpens = 0
  capacityDeferrals = 0
  sourceBusyDeferrals = 0
  checkpointContinuations = 0

  register(): Release { return this.claim() }

  async open(reader: RevisionReader, fileId: Uint8Array, signal: AbortSignal): Promise<OpenedRevision> {
    this.#opening += 1
    this.peakOpening = Math.max(this.peakOpening, this.#opening)
    if (this.overbooked) this.lookaheadOpens += 1
    try { return await reader.open(fileId, signal) }
    finally { this.#opening -= 1 }
  }
}

export class FileAdmission {
  readonly #window: FileSlots
  readonly #writers: FileSlots
  readonly #demand: WriterDemand
  #releaseWindow: Release | undefined
  #releaseDemand: Release | undefined
  #releaseWriter: Release | undefined
  #continued = false

  constructor(window: FileSlots, writers: FileSlots, demand: WriterDemand) {
    this.#window = window
    this.#writers = writers
    this.#demand = demand
  }

  async prepare(): Promise<void> {
    this.#releaseWindow ??= await this.#window.take()
  }

  get isLookahead(): boolean {
    return this.#releaseDemand === undefined ? this.#demand.full : this.#demand.overbooked
  }

  open(reader: RevisionReader, fileId: Uint8Array, signal: AbortSignal): Promise<OpenedRevision> {
    this.#releaseDemand ??= this.#demand.register()
    return this.#demand.open(reader, fileId, signal)
  }

  async deferUntilNeeded(reason: 'capacity' | 'source-busy'): Promise<void> {
    if (reason === 'capacity') this.#demand.capacityDeferrals += 1
    else this.#demand.sourceBusyDeferrals += 1
    // Do not reserve a physical writer during backoff. An already prepared
    // sibling may need it to finish reading and free the sender's capacity.
    this.#releaseDemand?.()
    this.#releaseDemand = undefined
    this.#releaseDemand = await this.#demand.take()
  }

  async beginOutput(geometry: FileGeometry): Promise<void> {
    this.#releaseWriter = await this.#writers.take()
    // A single reply can overlap the next open. Streaming files keep their
    // window slots so long reads cannot strand a queue of unused leases.
    if (geometry.blockCount <= 1n) this.releaseWindow()
  }

  retry(kind: 'checkpoint' | 'restart'): void {
    // Preserve a stream's place once, without retaining a writer or lease.
    // A repeatedly interrupted file then rejoins the ordinary FIFO.
    if (kind === 'checkpoint' && this.#releaseWindow !== undefined && !this.#continued) {
      this.#continued = true
      this.#demand.checkpointContinuations += 1
    } else this.releaseWindow()
  }

  releaseWindow(): void {
    this.#releaseWindow?.()
    this.#releaseWindow = undefined
  }

  finishOutput(): void {
    this.#releaseWriter?.()
    this.#releaseWriter = undefined
    this.#releaseDemand?.()
    this.#releaseDemand = undefined
  }
}

export class FilePipeline {
  readonly #files: FileSlots
  readonly #window: FileSlots
  readonly #demand: WriterDemand
  readonly #writers: FileSlots
  readonly #active = new Set<Promise<void>>()

  constructor(output: TransferOutputCapabilities, signal: AbortSignal) {
    const writers = Math.max(1, output.maxConcurrentFiles)
    const window = Math.min(writers, MAX_REVISION_WINDOW)
    this.#window = new FileSlots(window, signal)
    this.#demand = new WriterDemand(writers, signal)
    this.#writers = new FileSlots(writers, signal)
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
    return new FileAdmission(this.#window, this.#writers, this.#demand)
  }

  async drain(): Promise<void> {
    await Promise.allSettled(this.#active)
  }

  get stats() {
    return {
      revisionWindow: this.#window.limit, writerLimit: this.#writers.limit,
      peakOpening: this.#demand.peakOpening, peakWriters: this.#writers.peak,
      windowWaits: this.#window.waits, writerWaits: this.#writers.waits,
      lookaheadOpens: this.#demand.lookaheadOpens,
      capacityDeferrals: this.#demand.capacityDeferrals,
      sourceBusyDeferrals: this.#demand.sourceBusyDeferrals,
      checkpointContinuations: this.#demand.checkpointContinuations,
    }
  }
}
