export type WireSlotPriority = 'interactive' | 'primary'

interface QueueWaiter {
  readonly signal: AbortSignal
  readonly onAbort: () => void
  readonly resolve: (release: () => void) => void
  readonly reject: (reason: unknown) => void
}

interface WireSlotWaiter extends QueueWaiter {
  readonly priority: WireSlotPriority
}

/**
 * Bounded FIFO gate limiting concurrent `loadDirectory` staging transactions
 * (`CatalogPageStore.begin`) so simultaneous full-directory loads cannot thrash
 * pinned transfer storage, while staying orthogonal to interactive `browsePage`
 * and streaming `scanDirectory` RPC admission.
 */
export class DirectoryLoadGate {
  readonly #limit: number
  readonly #waiters: QueueWaiter[] = []
  #active = 0
  #closed = false
  #closeReason: unknown

  constructor(limit: number) {
    this.#limit = limit
  }

  tryAcquire(): (() => void) | undefined {
    if (this.#closed || this.#active >= this.#limit || this.#waiters.length > 0) {
      return undefined
    }
    this.#active += 1
    return this.#makeRelease()
  }

  acquire(signal: AbortSignal): Promise<() => void> {
    if (this.#closed) {
      return Promise.reject(this.#closeReason ?? new DOMException('Catalog client closed', 'AbortError'))
    }
    if (signal.aborted) {
      return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
    const immediate = this.tryAcquire()
    if (immediate !== undefined) {
      return Promise.resolve(immediate)
    }
    return new Promise<() => void>((resolve, reject) => {
      const waiter: QueueWaiter = {
        signal,
        onAbort: () => {
          this.#removeWaiter(waiter)
          reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
        },
        resolve,
        reject,
      }
      signal.addEventListener('abort', waiter.onAbort, { once: true })
      this.#waiters.push(waiter)
    })
  }

  close(reason: unknown): void {
    if (this.#closed) return
    this.#closed = true
    this.#closeReason = reason
    const pending = [...this.#waiters]
    this.#waiters.length = 0
    for (const waiter of pending) {
      waiter.signal.removeEventListener('abort', waiter.onAbort)
      waiter.reject(reason)
    }
  }

  #makeRelease(): () => void {
    let released = false
    return () => {
      if (released) return
      released = true
      this.#active = Math.max(0, this.#active - 1)
      this.#drain()
    }
  }

  #drain(): void {
    while (!this.#closed && this.#active < this.#limit && this.#waiters.length > 0) {
      const next = this.#waiters.shift()!
      next.signal.removeEventListener('abort', next.onAbort)
      this.#active += 1
      next.resolve(this.#makeRelease())
    }
  }

  #removeWaiter(waiter: QueueWaiter): void {
    const index = this.#waiters.indexOf(waiter)
    if (index >= 0) {
      this.#waiters.splice(index, 1)
    }
  }
}

/**
 * Single authoritative per-RPC wire concurrency scheduler shared by every
 * active wire flight in one `CatalogClient`.
 *
 * Every active wire RPC holds exactly one slot (`0 <= active <= limit`),
 * eliminating caller/flight double-counting and ensuring multi-page
 * `loadDirectory` / `scanDirectory` pipelines never block interactive
 * `browsePage` across whole directories:
 * - `interactive` (`browsePage`): wakes ahead of queued `primary` RPCs while a
 *   bounded consecutive-grant counter guarantees queued loads never starve.
 * - `primary` (page 0 and pipeline head pages): bounded fairly within `limit`.
 * - `speculative` (pipeline lookahead and `BrowseSession` next-page prefetch):
 *   non-blocking, capped at `speculativeLimit = limit - 1` when `limit > 2`,
 *   and yields immediately whenever any primary or interactive waiter is queued.
 */
export class WirePageSlotPool {
  readonly #limit: number
  readonly #speculativeLimit: number
  readonly #interactiveWaiters: WireSlotWaiter[] = []
  readonly #primaryWaiters: WireSlotWaiter[] = []
  readonly #speculativeWakeListeners = new Set<() => void>()
  #active = 0
  #consecutiveInteractiveGrants = 0
  #closed = false
  #closeReason: unknown

  constructor(limit: number) {
    this.#limit = limit
    this.#speculativeLimit = limit <= 2 ? limit : limit - 1
  }

  get speculativeLimit(): number {
    return this.#speculativeLimit
  }

  get hasWaiters(): boolean {
    return this.#interactiveWaiters.length > 0 || this.#primaryWaiters.length > 0
  }

  tryAcquirePrimary(): (() => void) | undefined {
    if (this.#closed || this.#active >= this.#limit || this.hasWaiters) {
      return undefined
    }
    this.#active += 1
    return this.#makeRelease()
  }

  acquire(priority: WireSlotPriority, signal: AbortSignal): Promise<() => void> {
    if (this.#closed) {
      return Promise.reject(this.#closeReason ?? new DOMException('Catalog client closed', 'AbortError'))
    }
    if (signal.aborted) {
      return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
    if (this.#active < this.#limit && !this.hasWaiters) {
      this.#active += 1
      return Promise.resolve(this.#makeRelease())
    }
    return new Promise<() => void>((resolve, reject) => {
      const waiter: WireSlotWaiter = {
        priority,
        signal,
        onAbort: () => {
          this.#removeWaiter(waiter)
          reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
          this.#notifySpeculativeIfAvailable()
        },
        resolve,
        reject,
      }
      signal.addEventListener('abort', waiter.onAbort, { once: true })
      const queue = priority === 'interactive' ? this.#interactiveWaiters : this.#primaryWaiters
      queue.push(waiter)
    })
  }

  tryAcquireSpeculative(): (() => void) | undefined {
    if (this.#closed || this.hasWaiters || this.#active >= this.#speculativeLimit) {
      return undefined
    }
    this.#active += 1
    return this.#makeRelease()
  }

  subscribeSpeculativeWake(listener: () => void): () => void {
    this.#speculativeWakeListeners.add(listener)
    return () => {
      this.#speculativeWakeListeners.delete(listener)
    }
  }

  close(reason: unknown): void {
    if (this.#closed) return
    this.#closed = true
    this.#closeReason = reason
    this.#speculativeWakeListeners.clear()
    const waiters = [...this.#interactiveWaiters, ...this.#primaryWaiters]
    this.#interactiveWaiters.length = 0
    this.#primaryWaiters.length = 0
    for (const waiter of waiters) {
      waiter.signal.removeEventListener('abort', waiter.onAbort)
      waiter.reject(reason)
    }
  }

  #makeRelease(): () => void {
    let released = false
    return () => {
      if (released) return
      released = true
      this.#active = Math.max(0, this.#active - 1)
      this.#drain()
      this.#notifySpeculativeIfAvailable()
    }
  }

  #drain(): void {
    while (!this.#closed && this.#active < this.#limit) {
      const next = this.#dequeueNext()
      if (next === undefined) return
      next.signal.removeEventListener('abort', next.onAbort)
      this.#active += 1
      next.resolve(this.#makeRelease())
    }
  }

  #dequeueNext(): WireSlotWaiter | undefined {
    const hasInteractive = this.#interactiveWaiters.length > 0
    const hasPrimary = this.#primaryWaiters.length > 0
    if (!hasInteractive && !hasPrimary) return undefined
    if (hasInteractive && (!hasPrimary || this.#consecutiveInteractiveGrants < this.#limit)) {
      this.#consecutiveInteractiveGrants = hasPrimary ? this.#consecutiveInteractiveGrants + 1 : 0
      return this.#interactiveWaiters.shift()
    }
    this.#consecutiveInteractiveGrants = 0
    return this.#primaryWaiters.shift()
  }

  #removeWaiter(waiter: WireSlotWaiter): void {
    const queue = waiter.priority === 'interactive' ? this.#interactiveWaiters : this.#primaryWaiters
    const index = queue.indexOf(waiter)
    if (index >= 0) queue.splice(index, 1)
  }

  #notifySpeculativeIfAvailable(): void {
    if (this.#closed || this.hasWaiters || this.#active >= this.#speculativeLimit) {
      return
    }
    const listeners = [...this.#speculativeWakeListeners]
    for (const notify of listeners) notify()
  }
}

export type PipelineFetchMode = 'head' | 'speculative'

export interface PipelinePageSettlement<T> {
  readonly value: T
  readonly finish: () => void
}

type WorkerOutcome<T> =
  | { readonly ok: true; readonly value: T; readonly finish: () => void }
  | { readonly ok: false; readonly error: unknown }

export interface BoundedPagePipelineOptions<T> {
  readonly pageCount: number
  readonly startPageIndex?: number
  readonly windowSize: number
  readonly subscribeWake: (listener: () => void) => () => void
  readonly signal: AbortSignal
  /**
   * Starts fetching `pageIndex`. In `'head'` mode (the awaited next page with
   * zero in-flight workers), returns a Promise honoring `signal`; in
   * `'speculative'` mode, returns `undefined` when speculative capacity is busy
   * (while cache hits and active flight joins still proceed immediately).
   * Each settled page carries a one-shot `finish()` releasing its flight waiter:
   * out-of-order buffered pages call `finish()` immediately so wire slots never
   * stall behind an earlier page, while in-order head pages call `finish()`
   * right after synchronous `consumePage` so queued waiters observe updated state.
   */
  readonly startPage: (
    pageIndex: number,
    mode: PipelineFetchMode,
    signal: AbortSignal,
  ) => Promise<PipelinePageSettlement<T>> | undefined
  readonly consumePage: (pageIndex: number, value: T) => void
}

/**
 * Fetches pages `startPageIndex..pageCount-1` within a bounded sliding window
 * (at most `windowSize` pages in flight or buffered) and invokes `consumePage`
 * strictly in ascending `pageIndex` order. Always aborts and drains launched
 * workers before returning or rejecting so storage cleanup never races late
 * fetches.
 */
export async function runBoundedPagePipeline<T>(
  options: BoundedPagePipelineOptions<T>,
): Promise<void> {
  const { pageCount, windowSize, subscribeWake, signal, startPage, consumePage } = options
  const startPageIndex = options.startPageIndex ?? 1
  if (startPageIndex >= pageCount) return
  signal.throwIfAborted()

  const maxWindow = Math.min(windowSize, pageCount - startPageIndex)
  const pipelineAbort = new AbortController()
  const onParentAbort = () => {
    pipelineAbort.abort(signal.reason ?? new DOMException('Catalog load aborted', 'AbortError'))
  }
  signal.addEventListener('abort', onParentAbort, { once: true })
  if (signal.aborted) onParentAbort()

  let nextDeliver = startPageIndex
  let nextDispatch = startPageIndex
  let dirInFlight = 0
  let firstFailurePage: number | undefined
  const inFlight = new Map<number, Promise<void>>()
  const ready = new Map<number, WorkerOutcome<T>>()
  let wakeResolve: (() => void) | undefined

  const wake = (): void => {
    const resolve = wakeResolve
    wakeResolve = undefined
    resolve?.()
  }

  const deliverReady = (): void => {
    while (nextDeliver < pageCount && ready.has(nextDeliver)) {
      pipelineAbort.signal.throwIfAborted()
      const pageIndex = nextDeliver
      const outcome = ready.get(pageIndex)!
      ready.delete(pageIndex)
      nextDeliver += 1
      if (!outcome.ok) {
        throw outcome.error
      }
      try {
        consumePage(pageIndex, outcome.value)
      } catch (error) {
        // Abort the pipeline before releasing the wire slot so synchronous
        // slot-wake callbacks cannot dispatch doomed speculative pages.
        if (!pipelineAbort.signal.aborted) {
          pipelineAbort.abort(new DOMException('Catalog page pipeline aborted', 'AbortError'))
        }
        throw error
      } finally {
        outcome.finish()
      }
    }
  }

  const pump = (demandHead: boolean): void => {
    if (pipelineAbort.signal.aborted) return
    while (nextDispatch < pageCount && (nextDispatch - nextDeliver) < maxWindow) {
      const pageIndex = nextDispatch
      // Once an earlier page has failed, never dispatch later pages that will
      // be discarded as soon as sequential consumption reaches the failure.
      if (firstFailurePage !== undefined && pageIndex > firstFailurePage) return
      const isHead = demandHead && pageIndex === nextDeliver && dirInFlight === 0
      const pending = startPage(pageIndex, isHead ? 'head' : 'speculative', pipelineAbort.signal)
      if (pending === undefined) return
      nextDispatch += 1
      dirInFlight += 1
      const worker = pending.then(
        (settled) => {
          dirInFlight -= 1
          inFlight.delete(pageIndex)
          if (pipelineAbort.signal.aborted) {
            settled.finish()
          } else {
            // Release out-of-order speculative pages immediately so buffered
            // lookahead never holds a wire slot while waiting on an earlier page.
            if (pageIndex !== nextDeliver) {
              settled.finish()
            }
            ready.set(pageIndex, { ok: true, value: settled.value, finish: settled.finish })
          }
          wake()
          pump(false)
        },
        (error: unknown) => {
          dirInFlight -= 1
          inFlight.delete(pageIndex)
          if (!pipelineAbort.signal.aborted) {
            ready.set(pageIndex, { ok: false, error })
            if (firstFailurePage === undefined || pageIndex < firstFailurePage) {
              firstFailurePage = pageIndex
            }
          }
          wake()
          pump(false)
        },
      )
      inFlight.set(pageIndex, worker)
    }
  }

  const waitForNext = (): Promise<void> => {
    pipelineAbort.signal.throwIfAborted()
    return new Promise<void>((resolve, reject) => {
      const onAbort = () => {
        if (wakeResolve === onWake) wakeResolve = undefined
        reject(pipelineAbort.signal.reason ?? new DOMException('Catalog load aborted', 'AbortError'))
      }
      const onWake = () => {
        pipelineAbort.signal.removeEventListener('abort', onAbort)
        resolve()
      }
      wakeResolve = onWake
      pipelineAbort.signal.addEventListener('abort', onAbort, { once: true })
    })
  }

  const unsubscribeWake = subscribeWake(() => pump(false))
  try {
    while (nextDeliver < pageCount) {
      pipelineAbort.signal.throwIfAborted()
      if (!ready.has(nextDeliver)) {
        pump(true)
        while (!ready.has(nextDeliver)) {
          await waitForNext()
        }
      }
      deliverReady()
      pump(false)
    }
  } finally {
    unsubscribeWake()
    signal.removeEventListener('abort', onParentAbort)
    if (!pipelineAbort.signal.aborted) {
      pipelineAbort.abort(new DOMException('Catalog page pipeline finished', 'AbortError'))
    }
    for (const outcome of ready.values()) {
      if (outcome.ok) outcome.finish()
    }
    ready.clear()
    if (inFlight.size > 0) {
      await Promise.allSettled([...inFlight.values()])
    }
  }
}
