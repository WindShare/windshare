import { MAXIMUM_CHUNK_BYTES } from '../../catalog/records'
import { bigintToSafeNumber, type FileGeometry } from '../geometry'
import type { BlockRecord } from '../records'
import type { ContentPriority } from './selection'

export const RANGE_READ_AHEAD_FACTOR = 4

export interface OutputPosition {
  readonly distance: bigint
  readonly followingBytes: number
}

export const IMMEDIATE_OUTPUT: OutputPosition = { distance: 0n, followingBytes: 0 }

export interface BlockConsumer {
  readonly lastServed: () => number
  readonly position: OutputPosition
  readonly readiness: () => 'ready' | 'network' | 'consumer'
  readonly acquire: () => (() => void) | undefined
  readonly ready: (signal: AbortSignal) => Promise<void>
}
export const IMMEDIATE_BLOCK_CONSUMER: BlockConsumer = {
  lastServed: () => 0, position: IMMEDIATE_OUTPUT, readiness: () => 'ready', acquire: () => () => undefined,
  ready: async signal => { signal.throwIfAborted() },
}

/** Output holdings cannot borrow the interactive frontier: a sink may never resume. */
export class RangeBufferBudget {
  readonly #maximum: number
  readonly #interactive: number
  readonly #listeners = new Set<() => void>()
  #used = 0
  #turn = 0

  nextTurn(): number { return ++this.#turn }

  constructor(maximum: number, interactive = MAXIMUM_CHUNK_BYTES) {
    if (!Number.isSafeInteger(maximum) || maximum <= 0) throw new RangeError('Range buffer budget must be positive')
    this.#maximum = maximum
    this.#interactive = Math.min(interactive, Math.floor(maximum / 2))
  }

  available(bytes: number, priority: ContentPriority): boolean {
    if (!Number.isSafeInteger(bytes) || bytes <= 0 || bytes > this.#maximum) {
      throw new RangeError('Block exceeds the range buffer budget')
    }
    const ceiling = priority === 'preview' ? this.#maximum : Math.max(bytes, this.#maximum - this.#interactive)
    return this.#used + bytes <= ceiling
  }

  reserve(bytes: number, priority: ContentPriority): (() => void) | undefined {
    if (!this.available(bytes, priority)) return undefined
    this.#used += bytes
    let released = false
    return () => {
      if (released) return
      released = true
      this.#used -= bytes
      for (const listener of this.#listeners) listener()
    }
  }

  wake(): void { queueMicrotask(() => { for (const listener of this.#listeners) listener() }) }

  subscribe(listener: () => void): () => void {
    this.#listeners.add(listener)
    return () => { this.#listeners.delete(listener) }
  }
}

interface BlockWindowOptions {
  readonly first: bigint
  readonly end: bigint
  readonly parallel: number
  readonly priority: ContentPriority
  readonly budget: RangeBufferBudget
  readonly geometry: FileGeometry
  readonly read: (index: bigint, consumer: BlockConsumer) => Promise<BlockRecord>
}

interface BufferedBlock {
  readonly result: Promise<BlockRecord>
  readonly release: () => void
}

/** Descriptors are cheap; byte ownership starts only when the allocator admits work. */
export class OrderedBlockWindow {
  readonly #pending = new Map<bigint, BufferedBlock>()
  readonly #options: BlockWindowOptions
  readonly #deliveryEnd: bigint
  #scheduled: bigint
  #emitted: bigint
  #admitting: bigint
  #active = 0
  #lastServed = 0
  #closed = false

  constructor(options: BlockWindowOptions) {
    this.#options = options
    this.#deliveryEnd = options.end > options.first ? options.geometry.blockPlaintext(options.end - 1n).end : 0n
    this.#scheduled = options.first
    this.#emitted = options.first
    this.#admitting = options.first
    this.#fill()
  }

  async next(signal: AbortSignal): Promise<BlockRecord> {
    signal.throwIfAborted()
    const entry = this.#pending.get(this.#emitted)
    if (entry === undefined) throw new Error('Output frontier has no queued block')
    return entry.result
  }

  consumed(): void {
    const entry = this.#pending.get(this.#emitted)
    if (entry === undefined) throw new Error('Output frontier has no reserved block')
    this.#pending.delete(this.#emitted++)
    entry.release()
    this.#fill()
  }

  async close(): Promise<void> {
    this.#closed = true
    await Promise.allSettled([...this.#pending.values()].map(entry => entry.result))
    for (const entry of this.#pending.values()) entry.release()
    this.#pending.clear()
  }

  #fill(): void {
    while (!this.#closed && this.#scheduled < this.#options.end &&
      this.#pending.size < this.#options.parallel * RANGE_READ_AHEAD_FACTOR) {
      const index = this.#scheduled++
      const block = this.#options.geometry.blockPlaintext(index)
      const bytes = bigintToSafeNumber(block.end - block.start, 'buffered block bytes')
      // Reject impossible geometry before publishing a descriptor that could
      // otherwise wait forever for capacity.
      this.#options.budget.available(bytes, this.#options.priority)
      let release: (() => void) | undefined
      const reserve = () => {
        if (release !== undefined) return true
        // Cached or shared later blocks must not consume the capacity needed
        // by this output's first unadmitted block.
        if (index !== this.#admitting) return false
        release = this.#options.budget.reserve(bytes, this.#options.priority)
        if (release === undefined) return false
        this.#admitting++
        this.#options.budget.wake()
        return true
      }
      // Only blocks requested by this reader can amortize a trial. The rest
      // of a file may already be on disk or outside a preview's range.
      const distance = () => index > this.#emitted ? index - this.#emitted : 0n
      const consumer: BlockConsumer = {
        lastServed: () => this.#lastServed,
        position: {
          get distance() { return distance() },
          followingBytes: Number(this.#deliveryEnd - block.end),
        },
        readiness: () => {
          if (release === undefined && (index !== this.#admitting ||
            !this.#options.budget.available(bytes, this.#options.priority))) return 'consumer'
          // Active network reads and retained output use different allowances.
          // A full read window can still benefit from faster network supply.
          return this.#active < this.#options.parallel ? 'ready' : 'network'
        },
        acquire: () => {
          if (this.#active >= this.#options.parallel || !reserve()) return undefined
          this.#active++
          this.#lastServed = this.#options.budget.nextTurn()
          let finished = false
          return () => { if (!finished) { finished = true; this.#active-- } }
        },
        ready: signal => this.#ready(reserve, signal),
      }
      const result = this.#options.read(index, consumer)
      result.catch(() => undefined)
      this.#pending.set(index, { result, release: () => { release?.(); release = undefined } })
    }
  }

  async #ready(reserve: () => boolean, signal: AbortSignal): Promise<void> {
    signal.throwIfAborted()
    if (reserve()) return
    await new Promise<void>((resolve, reject) => {
      const finish = (error?: unknown) => {
        unsubscribe()
        signal.removeEventListener('abort', abort)
        if (error !== undefined) reject(error)
        else resolve()
      }
      const abort = () => finish(signal.reason)
      const unsubscribe = this.#options.budget.subscribe(() => { if (reserve()) finish() })
      signal.addEventListener('abort', abort, { once: true })
      if (signal.aborted) abort()
      else if (reserve()) finish()
    })
  }
}
