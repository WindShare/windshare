import { fitsSingleFragment } from '../content/flow'
import type { FileRevisionDescriptor } from '../content/records'

// More concurrent frontiers change lane selection, even if every file has just one block.
const MAX_CONCURRENT_FILE_READS = 4

type Release = () => void

class AdmissionQueue {
  readonly #signal: AbortSignal
  readonly #waiting = new Set<() => boolean>()
  #waits = 0

  constructor(signal: AbortSignal) { this.#signal = signal }

  get waits(): number { return this.#waits }

  async take<T>(claim: () => T | undefined): Promise<T> {
    const signal = this.#signal
    signal.throwIfAborted()
    if (!this.#waiting.size) {
      const permit = claim()
      if (permit !== undefined) return permit
    }
    this.#waits += 1
    return new Promise<T>((resolve, reject) => {
      const wake = () => {
        const permit = claim()
        if (permit === undefined) return false
        signal.removeEventListener('abort', cancel)
        resolve(permit)
        return true
      }
      const cancel = () => {
        this.#waiting.delete(wake)
        reject(signal.reason)
      }
      this.#waiting.add(wake)
      signal.addEventListener('abort', cancel, { once: true })
    })
  }

  dispatch(): void {
    if (this.#signal.aborted) return
    // A steady supply of short replies must never bypass a waiting stream.
    for (const wake of this.#waiting) {
      if (!wake()) break
      this.#waiting.delete(wake)
    }
  }
}

export class FileSlots {
  readonly limit: number
  readonly #queue: AdmissionQueue
  #used = 0

  constructor(limit: number, signal: AbortSignal) {
    this.limit = limit
    this.#queue = new AdmissionQueue(signal)
  }

  get waits(): number { return this.#queue.waits }

  take(): Promise<Release> {
    return this.#queue.take(() => {
      if (this.#used >= this.limit) return undefined
      this.#used += 1
      return this.#release
    })
  }

  readonly #release = () => {
    this.#used -= 1
    this.#queue.dispatch()
  }
}

export interface WriterPermit {
  finishReading(): void
  release(): void
}

/** Acquire both resources atomically so a queued writer cannot hoard read capacity. */
export class FileWriters {
  readonly writerLimit: number
  readonly readerLimit: number
  readonly #queue: AdmissionQueue
  #readers = 0
  #writers = 0
  #peakReaders = 0
  #peakWriters = 0

  constructor(limit: number, signal: AbortSignal) {
    this.writerLimit = Math.max(1, limit)
    this.readerLimit = Math.min(this.writerLimit, MAX_CONCURRENT_FILE_READS)
    this.#queue = new AdmissionQueue(signal)
  }

  take(revision: FileRevisionDescriptor): Promise<WriterPermit> {
    const ceiling = fitsSingleFragment(revision) ? this.writerLimit : this.readerLimit
    return this.#queue.take(() => {
      if (this.#readers >= this.readerLimit || this.#writers >= ceiling) return undefined
      this.#readers += 1
      this.#writers += 1
      this.#peakReaders = Math.max(this.#peakReaders, this.#readers)
      this.#peakWriters = Math.max(this.#peakWriters, this.#writers)
      let reading = true
      return {
        finishReading: () => {
          reading = false
          this.#readers -= 1
          this.#queue.dispatch()
        },
        release: () => {
          // A failed open, cancelled read or checkpoint retry skips publication.
          if (reading) this.#readers -= 1
          this.#writers -= 1
          this.#queue.dispatch()
        },
      }
    })
  }

  get stats() {
    return {
      readerLimit: this.readerLimit, writerLimit: this.writerLimit,
      peakReaders: this.#peakReaders, peakWriters: this.#peakWriters, admissionWaits: this.#queue.waits,
    }
  }
}
