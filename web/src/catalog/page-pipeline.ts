import { awaitWithAbort, CatalogClientError } from './errors'

export type WireSlotPriority = 'interactive' | 'primary'
export type PipelineFetchMode = 'head' | 'speculative'
export type PipelineConsumeAction = 'continue' | 'stop' | void

const NEVER_ABORTED_SIGNAL = new AbortController().signal
const STOP_PIPELINE_REASON = new DOMException('Catalog page pipeline stopped', 'AbortError')
const ABORT_PIPELINE_REASON = new DOMException('Catalog page pipeline aborted', 'AbortError')
const FINISHED_PIPELINE_REASON = new DOMException('Catalog page pipeline finished', 'AbortError')

interface WireSlotWaiter {
  readonly priority: WireSlotPriority
  readonly signal: AbortSignal
  readonly onAbort: () => void
  readonly resolve: (release: () => void) => void
  readonly reject: (reason: unknown) => void
}

/**
 * Single authoritative per-RPC wire concurrency scheduler shared by every
 * active wire flight in one `CatalogClient`.
 *
 * Every active wire RPC holds exactly one slot (`0 <= active <= limit`),
 * matching the sender's per-session catalog concurrency budget and ensuring
 * multi-page `loadDirectory` / streaming scans never block interactive
 * `browsePage` across whole directories:
 * - `interactive` (`browsePage`): wakes ahead of queued `primary` RPCs while a
 *   bounded consecutive-grant counter guarantees queued loads never starve.
 * - `primary` (page 0 and pipeline head pages): bounded fairly within `limit`.
 * - `speculative` (pipeline lookahead and `BrowseSession` next-page prefetch):
 *   non-blocking, capped at `speculativeLimit = limit - 1` when `limit > 2`,
 *   and yields immediately whenever any primary or interactive waiter is queued.
 */
class WirePageSlotPool {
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

interface WireFlight<T> {
  readonly key: string
  readonly generationText: string | undefined
  readonly controller: AbortController
  readonly promise: Promise<T>
  readonly releaseWireSlot: () => void
  waiters: number
  settled: boolean
}

/**
 * Deduplicated per-key wire-flight table coupled to `WirePageSlotPool`.
 *
 * Invariants:
 * - Every active `WireFlight` owns exactly one wire slot for the duration of
 *   its underlying wire RPC and releases it internally on settlement; callers
 *   never manage wire-slot lifetimes, and joining an active flight consumes 0
 *   extra slots.
 * - `#flights` tracks only already-admitted, non-aborted wire-active flights
 *   (never queued waiters), so joining an active flight can never deadlock.
 */
export class WireFlightPool<T> {
  readonly #slots: WirePageSlotPool
  /** Joinable, non-aborted wire-active fetches keyed by `${directoryIdText}#${pageIndex}`. */
  readonly #flights = new Map<string, WireFlight<T>>()
  /** All unsettled wire fetches, including detached aborted flights pending close cleanup. */
  readonly #pendingFlights = new Set<WireFlight<T>>()
  #closed = false

  constructor(maximumConcurrentWireFetches: number) {
    this.#slots = new WirePageSlotPool(maximumConcurrentWireFetches)
  }

  get speculativeLimit(): number {
    return this.#slots.speculativeLimit
  }

  subscribeSpeculativeWake(listener: () => void): () => void {
    return this.#slots.subscribeSpeculativeWake(listener)
  }

  tryAcquirePrimary(): (() => void) | undefined {
    return this.#slots.tryAcquirePrimary()
  }

  tryAcquireSpeculative(): (() => void) | undefined {
    return this.#slots.tryAcquireSpeculative()
  }

  async acquire(priority: WireSlotPriority, signal: AbortSignal): Promise<() => void> {
    const release = await this.#slots.acquire(priority, signal)
    if (this.#closed || signal.aborted) {
      release()
      signal.throwIfAborted()
      throw new CatalogClientError('Catalog client is closed')
    }
    return release
  }

  joinActive(
    key: string,
    generationText: string | undefined,
    signal: AbortSignal | undefined,
    beforeJoin?: () => void,
  ): Promise<T> | undefined {
    const flight = this.#flights.get(key)
    if (flight === undefined || this.#closed || flight.controller.signal.aborted) {
      return undefined
    }
    if (!generationsCompatible(generationText, flight.generationText)) {
      return undefined
    }
    if (signal?.aborted) {
      return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
    if (beforeJoin !== undefined) {
      // Run admission checks before reserving a waiter so a throwing callback
      // never leaves an unreleased ghost waiter pinning the underlying RPC.
      beforeJoin()
      if (this.#closed || signal?.aborted) {
        return rejectedPrecondition(signal ?? NEVER_ABORTED_SIGNAL)
      }
      if (this.#flights.get(key) !== flight || flight.controller.signal.aborted) {
        return undefined
      }
    }
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    return this.#awaitReserved(flight, signal, releaseWaiter)
  }

  launchAndAwait(
    key: string,
    generationText: string | undefined,
    releaseWireSlot: () => void,
    signal: AbortSignal | undefined,
    execute: (flightSignal: AbortSignal, detachAndReleaseSlot: () => void) => Promise<T>,
  ): Promise<T> {
    if (this.#closed || signal?.aborted) {
      releaseWireSlot()
      return rejectedPrecondition(signal ?? NEVER_ABORTED_SIGNAL)
    }
    const controller = new AbortController()
    const flight: WireFlight<T> = {
      key,
      generationText,
      controller,
      promise: Promise.resolve() as unknown as Promise<T>,
      releaseWireSlot,
      waiters: 0,
      settled: false,
    }
    let detached = false
    const detachAndReleaseSlot = () => {
      detached = true
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      flight.releaseWireSlot()
    }
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    this.#pendingFlights.add(flight)
    const promise = execute(controller.signal, detachAndReleaseSlot).finally(() => {
      flight.settled = true
      this.#pendingFlights.delete(flight)
      detachAndReleaseSlot()
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight = Object.assign(flight, { promise })
    if (!this.#closed && !controller.signal.aborted && !detached) {
      this.#flights.set(key, activeFlight)
    }
    return this.#awaitReserved(activeFlight, signal, releaseWaiter)
  }

  beginClose(reason: unknown): void {
    this.#closed = true
    this.#slots.close(reason)
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    this.#flights.clear()
    const pending: Promise<unknown>[] = []
    for (const flight of this.#pendingFlights) {
      if (!flight.controller.signal.aborted) {
        flight.controller.abort(reason)
      }
      pending.push(flight.promise)
    }
    return pending
  }

  async #awaitReserved(
    flight: WireFlight<T>,
    signal: AbortSignal | undefined,
    releaseWaiter: () => void,
  ): Promise<T> {
    try {
      return await awaitWithAbort(flight.promise, signal)
    } finally {
      releaseWaiter()
    }
  }

  #releaseFlightWaiter(flight: WireFlight<T>): void {
    flight.waiters -= 1
    if (flight.waiters === 0 && !flight.settled) {
      this.#detachAndAbortFlight(flight)
    }
  }

  #reserveFlightWaiter(
    flight: WireFlight<T>,
    signal: AbortSignal | undefined,
  ): () => void {
    flight.waiters += 1
    let released = false
    const release = () => {
      if (released) return
      released = true
      signal?.removeEventListener('abort', release)
      this.#releaseFlightWaiter(flight)
    }
    // Detach synchronously on abort so cancelling a superseded waiter drops its
    // reference count immediately before a follow-up inspects #flights.
    signal?.addEventListener('abort', release, { once: true })
    return release
  }

  #detachAndAbortFlight(flight: WireFlight<T>): void {
    // Detach immediately before aborting so a rapid follow-up request on the
    // same (directory, page) starts a clean RPC instead of inheriting AbortError.
    if (this.#flights.get(flight.key) === flight) {
      this.#flights.delete(flight.key)
    }
    if (!flight.settled && !flight.controller.signal.aborted) {
      flight.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
    }
  }
}

export function rejectedPrecondition(signal: AbortSignal): Promise<never> {
  if (signal.aborted) {
    return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
  }
  return Promise.reject(new CatalogClientError('Catalog client is closed'))
}

function generationsCompatible(
  requested: string | undefined,
  flight: string | undefined,
): boolean {
  return requested === undefined || flight === undefined || requested === flight
}

type WorkerOutcome<T> =
  | { readonly ok: true; readonly value: T }
  | { readonly ok: false; readonly error: unknown }

export interface BoundedPagePipelineOptions<T> {
  readonly pageCount: number
  readonly startPageIndex?: number
  readonly windowSize: number
  readonly subscribeWake: (listener: () => void) => () => void
  readonly signal: AbortSignal
  /** Optional predicate checked before starting each page; returning false stops cleanly. */
  readonly shouldContinue?: () => boolean
  /**
   * Starts fetching `pageIndex`. In `'head'` mode (the awaited next page with
   * zero in-flight workers), returns a Promise honoring `signal`; in
   * `'speculative'` mode, returns `undefined` when speculative capacity is busy
   * (while cache hits and active flight joins still proceed immediately).
   */
  readonly startPage: (
    pageIndex: number,
    mode: PipelineFetchMode,
    signal: AbortSignal,
  ) => Promise<T> | undefined
  /** Consumes each page strictly in ascending order; returning `'stop'` halts cleanly. */
  readonly consumePage: (pageIndex: number, value: T) => PipelineConsumeAction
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
  const startPageIndex = options.startPageIndex ?? 1
  if (startPageIndex >= options.pageCount) return
  options.signal.throwIfAborted()
  const runner = new BoundedPagePipeline(options, startPageIndex)
  await runner.run()
}

class BoundedPagePipeline<T> {
  readonly #options: BoundedPagePipelineOptions<T>
  readonly #maxWindow: number
  readonly #pipelineAbort = new AbortController()
  readonly #inFlight = new Map<number, Promise<void>>()
  readonly #ready = new Map<number, WorkerOutcome<T>>()
  #nextDeliver: number
  #nextDispatch: number
  #dirInFlight = 0
  #firstFailurePage: number | undefined
  #stopped = false
  #wakeResolve: (() => void) | undefined

  constructor(options: BoundedPagePipelineOptions<T>, startPageIndex: number) {
    this.#options = options
    this.#maxWindow = Math.min(options.windowSize, options.pageCount - startPageIndex)
    this.#nextDeliver = startPageIndex
    this.#nextDispatch = startPageIndex
  }

  async run(): Promise<void> {
    const { signal, subscribeWake, pageCount } = this.#options
    const onParentAbort = () => {
      this.#pipelineAbort.abort(signal.reason ?? new DOMException('Catalog load aborted', 'AbortError'))
    }
    signal.addEventListener('abort', onParentAbort, { once: true })
    if (signal.aborted) onParentAbort()
    const unsubscribeWake = subscribeWake(() => this.#pump(false))
    try {
      while (!this.#stopped && this.#nextDeliver < pageCount) {
        this.#pipelineAbort.signal.throwIfAborted()
        await this.#awaitHeadReady()
        this.#deliverReady()
        this.#pump(false)
      }
    } catch (error) {
      if (!(this.#stopped && !signal.aborted)) {
        throw error
      }
    } finally {
      unsubscribeWake()
      signal.removeEventListener('abort', onParentAbort)
      if (!this.#pipelineAbort.signal.aborted) {
        this.#pipelineAbort.abort(FINISHED_PIPELINE_REASON)
      }
      this.#ready.clear()
      if (this.#inFlight.size > 0) {
        await Promise.allSettled([...this.#inFlight.values()])
      }
    }
    if (this.#stopped) {
      signal.throwIfAborted()
    }
  }

  async #awaitHeadReady(): Promise<void> {
    if (this.#ready.has(this.#nextDeliver)) return
    this.#pump(true)
    while (!this.#stopped && !this.#ready.has(this.#nextDeliver)) {
      await this.#waitForNext()
    }
  }

  #wake(): void {
    const resolve = this.#wakeResolve
    this.#wakeResolve = undefined
    resolve?.()
  }

  #stopEarly(): void {
    this.#stopped = true
    if (!this.#pipelineAbort.signal.aborted) {
      this.#pipelineAbort.abort(STOP_PIPELINE_REASON)
    }
    this.#wake()
  }

  #deliverReady(): void {
    const { pageCount, consumePage } = this.#options
    while (!this.#stopped && this.#nextDeliver < pageCount && this.#ready.has(this.#nextDeliver)) {
      this.#pipelineAbort.signal.throwIfAborted()
      const pageIndex = this.#nextDeliver
      const outcome = this.#ready.get(pageIndex)!
      this.#ready.delete(pageIndex)
      this.#nextDeliver += 1
      if (!outcome.ok) {
        throw outcome.error
      }
      try {
        if (consumePage(pageIndex, outcome.value) === 'stop') {
          this.#stopEarly()
          return
        }
      } catch (error) {
        if (!this.#pipelineAbort.signal.aborted) {
          this.#pipelineAbort.abort(ABORT_PIPELINE_REASON)
        }
        throw error
      }
    }
  }

  #pump(demandHead: boolean): void {
    if (this.#stopped || this.#pipelineAbort.signal.aborted) return
    const { pageCount, shouldContinue, startPage } = this.#options
    while (this.#nextDispatch < pageCount && (this.#nextDispatch - this.#nextDeliver) < this.#maxWindow) {
      const pageIndex = this.#nextDispatch
      // Once an earlier page has failed, never dispatch later pages that will
      // be discarded as soon as sequential consumption reaches the failure.
      if (this.#firstFailurePage !== undefined && pageIndex > this.#firstFailurePage) return
      if (shouldContinue !== undefined && !shouldContinue()) {
        this.#stopEarly()
        return
      }
      const isHead = demandHead && pageIndex === this.#nextDeliver && this.#dirInFlight === 0
      const pending = startPage(pageIndex, isHead ? 'head' : 'speculative', this.#pipelineAbort.signal)
      if (pending === undefined) return
      this.#nextDispatch += 1
      this.#dirInFlight += 1
      this.#trackWorker(pageIndex, pending)
    }
  }

  #trackWorker(pageIndex: number, pending: Promise<T>): void {
    const worker = pending.then(
      (value) => {
        this.#dirInFlight -= 1
        this.#inFlight.delete(pageIndex)
        if (!this.#pipelineAbort.signal.aborted) {
          this.#ready.set(pageIndex, { ok: true, value })
        }
        this.#wake()
        this.#pump(false)
      },
      (error: unknown) => {
        this.#dirInFlight -= 1
        this.#inFlight.delete(pageIndex)
        if (!this.#pipelineAbort.signal.aborted) {
          this.#ready.set(pageIndex, { ok: false, error })
          if (this.#firstFailurePage === undefined || pageIndex < this.#firstFailurePage) {
            this.#firstFailurePage = pageIndex
          }
        }
        this.#wake()
        this.#pump(false)
      },
    )
    this.#inFlight.set(pageIndex, worker)
  }

  #waitForNext(): Promise<void> {
    this.#pipelineAbort.signal.throwIfAborted()
    return new Promise<void>((resolve, reject) => {
      const onAbort = () => {
        if (this.#wakeResolve === onWake) this.#wakeResolve = undefined
        reject(this.#pipelineAbort.signal.reason ?? new DOMException('Catalog load aborted', 'AbortError'))
      }
      const onWake = () => {
        this.#pipelineAbort.signal.removeEventListener('abort', onAbort)
        resolve()
      }
      this.#wakeResolve = onWake
      this.#pipelineAbort.signal.addEventListener('abort', onAbort, { once: true })
    })
  }
}
