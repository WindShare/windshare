export type PrimaryAdmissionPriority = 'interactive' | 'load'

interface PrimaryAdmissionWaiter {
  readonly priority: PrimaryAdmissionPriority
  readonly signal: AbortSignal
  readonly onAbort: () => void
  readonly resolve: (release: () => void) => void
  readonly reject: (reason: unknown) => void
}

/**
 * Bounded, starvation-free primary admission queue shared by full-directory
 * loads (`loadDirectory`) and on-demand page fetches (`browsePage`).
 *
 * Interactive browse requests take precedence over queued background loads so
 * UI navigation stays responsive during active transfers, while a bounded
 * consecutive-grant counter guarantees queued loads never starve under
 * continuous interactive bursts. Cancelled waiters dequeue immediately.
 */
export class PrimaryAdmissionPool {
  readonly #limit: number
  readonly #interactiveWaiters: PrimaryAdmissionWaiter[] = []
  readonly #loadWaiters: PrimaryAdmissionWaiter[] = []
  #active = 0
  #consecutiveInteractiveGrants = 0
  #closed = false
  #closeReason: unknown

  constructor(limit: number) {
    this.#limit = limit
  }

  get active(): number {
    return this.#active
  }

  get hasWaiters(): boolean {
    return this.#interactiveWaiters.length > 0 || this.#loadWaiters.length > 0
  }

  acquire(priority: PrimaryAdmissionPriority, signal: AbortSignal): Promise<() => void> {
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
      const waiter: PrimaryAdmissionWaiter = {
        priority,
        signal,
        onAbort: () => {
          this.#removeWaiter(waiter)
          reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
        },
        resolve,
        reject,
      }
      signal.addEventListener('abort', waiter.onAbort, { once: true })
      const queue = priority === 'interactive' ? this.#interactiveWaiters : this.#loadWaiters
      queue.push(waiter)
    })
  }

  close(reason: unknown): void {
    if (this.#closed) return
    this.#closed = true
    this.#closeReason = reason
    const waiters = [...this.#interactiveWaiters, ...this.#loadWaiters]
    this.#interactiveWaiters.length = 0
    this.#loadWaiters.length = 0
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

  #dequeueNext(): PrimaryAdmissionWaiter | undefined {
    const hasInteractive = this.#interactiveWaiters.length > 0
    const hasLoad = this.#loadWaiters.length > 0
    if (!hasInteractive && !hasLoad) return undefined
    if (hasInteractive && (!hasLoad || this.#consecutiveInteractiveGrants < this.#limit)) {
      this.#consecutiveInteractiveGrants = hasLoad ? this.#consecutiveInteractiveGrants + 1 : 0
      return this.#interactiveWaiters.shift()
    }
    this.#consecutiveInteractiveGrants = 0
    return this.#loadWaiters.shift()
  }

  #removeWaiter(waiter: PrimaryAdmissionWaiter): void {
    const queue = waiter.priority === 'interactive' ? this.#interactiveWaiters : this.#loadWaiters
    const index = queue.indexOf(waiter)
    if (index >= 0) queue.splice(index, 1)
  }
}

/**
 * Shared two-tier page-fetch concurrency pool for one CatalogClient.
 *
 * Primary fetches (page 0, or the head page of an actively awaited directory
 * pipeline with zero in-flight workers) are admitted unconditionally so
 * concurrent directories never starve each other's forward progress or stall
 * behind an extra RTT waiting for speculative lookahead. Speculative lookahead
 * reserves one sender catalog worker whenever limit > 2; reserving a worker at
 * limit === 2 would collapse the sliding window to 1 and disable pipelining.
 * Any transient burst above limit immediately pauses further speculative
 * lookahead until active fetches drop below speculativeLimit.
 */
export class CatalogPageSlotPool {
  readonly #limit: number
  readonly #speculativeLimit: number
  #active = 0
  readonly #waiters = new Set<() => void>()

  constructor(limit: number) {
    this.#limit = limit
    this.#speculativeLimit = limit <= 2 ? limit : limit - 1
  }

  get limit(): number {
    return this.#limit
  }

  get speculativeLimit(): number {
    return this.#speculativeLimit
  }

  acquirePrimary(): () => void {
    this.#active += 1
    return this.#makeRelease()
  }

  tryAcquireSpeculative(): (() => void) | undefined {
    if (this.#active >= this.#speculativeLimit) return undefined
    this.#active += 1
    return this.#makeRelease()
  }

  subscribeWake(listener: () => void): () => void {
    this.#waiters.add(listener)
    return () => {
      this.#waiters.delete(listener)
    }
  }

  #makeRelease(): () => void {
    let released = false
    return () => {
      if (released) return
      released = true
      this.#active = Math.max(0, this.#active - 1)
      const listeners = [...this.#waiters]
      for (const notify of listeners) notify()
    }
  }
}

type WorkerOutcome<T> =
  | { readonly ok: true; readonly value: T }
  | { readonly ok: false; readonly error: unknown }

export interface BoundedPagePipelineOptions<T> {
  readonly pageCount: number
  readonly startPageIndex?: number
  readonly slots: CatalogPageSlotPool
  readonly signal: AbortSignal
  readonly fetchPage: (pageIndex: number, signal: AbortSignal) => Promise<T>
  readonly consumePage: (pageIndex: number, value: T) => Promise<void>
}

/**
 * Fetches pages startPageIndex..pageCount-1 within a bounded sliding window (at
 * most slots.speculativeLimit pages in flight or buffered) and invokes
 * consumePage strictly in ascending pageIndex order. Always aborts and drains
 * launched workers before returning or rejecting so storage cleanup never races
 * late fetches.
 */
export async function runBoundedPagePipeline<T>(
  options: BoundedPagePipelineOptions<T>,
): Promise<void> {
  const { pageCount, slots, signal, fetchPage, consumePage } = options
  const startPageIndex = options.startPageIndex ?? 1
  if (startPageIndex >= pageCount) return
  signal.throwIfAborted()

  const windowSize = Math.min(slots.speculativeLimit, pageCount - startPageIndex)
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

  const pump = (demandHead: boolean): void => {
    if (pipelineAbort.signal.aborted) return
    while (nextDispatch < pageCount && (nextDispatch - nextDeliver) < windowSize) {
      const pageIndex = nextDispatch
      // Once an earlier page has failed, never dispatch later pages that will
      // be discarded as soon as sequential consumption reaches the failure.
      if (firstFailurePage !== undefined && pageIndex > firstFailurePage) return
      const isHead = demandHead && pageIndex === nextDeliver && dirInFlight === 0
      const releaseSlot = isHead
        ? slots.acquirePrimary()
        : slots.tryAcquireSpeculative()
      if (releaseSlot === undefined) return
      nextDispatch += 1
      dirInFlight += 1
      const worker = invokeFetch(fetchPage, pageIndex, pipelineAbort.signal)
        .then(
          (value): WorkerOutcome<T> => ({ ok: true, value }),
          (error: unknown): WorkerOutcome<T> => ({ ok: false, error }),
        )
        .then((outcome) => {
          // Update local pipeline state before releasing the shared slot so
          // synchronous slot-wake listeners (including this pipeline's own
          // pump(false)) observe consistent in-flight, ready, and failure bounds.
          dirInFlight -= 1
          inFlight.delete(pageIndex)
          if (!pipelineAbort.signal.aborted) {
            ready.set(pageIndex, outcome)
            if (!outcome.ok && (firstFailurePage === undefined || pageIndex < firstFailurePage)) {
              firstFailurePage = pageIndex
            }
          }
          releaseSlot()
          wake()
        })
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

  const unsubscribeSlot = slots.subscribeWake(() => pump(false))
  try {
    while (nextDeliver < pageCount) {
      pipelineAbort.signal.throwIfAborted()
      if (!ready.has(nextDeliver)) {
        pump(true)
        while (!ready.has(nextDeliver)) {
          await waitForNext()
        }
      }
      pipelineAbort.signal.throwIfAborted()
      const pageIndex = nextDeliver
      const outcome = ready.get(pageIndex)!
      ready.delete(pageIndex)
      nextDeliver += 1
      if (!outcome.ok) {
        throw outcome.error
      }
      await consumePage(pageIndex, outcome.value)
      pump(false)
    }
  } finally {
    unsubscribeSlot()
    signal.removeEventListener('abort', onParentAbort)
    if (!pipelineAbort.signal.aborted) {
      pipelineAbort.abort(new DOMException('Catalog page pipeline finished', 'AbortError'))
    }
    ready.clear()
    if (inFlight.size > 0) {
      await Promise.allSettled([...inFlight.values()])
    }
  }
}

async function invokeFetch<T>(
  fetchPage: (pageIndex: number, signal: AbortSignal) => Promise<T>,
  pageIndex: number,
  signal: AbortSignal,
): Promise<T> {
  return await fetchPage(pageIndex, signal)
}
