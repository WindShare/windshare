import { awaitWithAbort, CatalogClientError } from './errors'
import { WirePageSlotPool, type WireSlotPriority } from './page-pipeline'

const NEVER_ABORTED_SIGNAL = new AbortController().signal

export interface SettledFlightValue<T> {
  readonly value: T
  readonly finish: () => void
}

export interface WireFlight<T> {
  readonly key: string
  readonly generationText: string | undefined
  readonly controller: AbortController
  readonly promise: Promise<T>
  readonly releaseWireSlot: () => void
  waiters: number
  settled: boolean
}

export type WireFlightAdmission<T> =
  | { readonly kind: 'admitted'; readonly releaseSlot: () => void }
  | { readonly kind: 'joined'; readonly flight: WireFlight<T>; readonly releaseWaiter: () => void }

interface QueuedFlightWaiter<T> {
  readonly generationText: string | undefined
  readonly adopt: (flight: WireFlight<T>) => boolean
}

/**
 * Deduplicated per-key wire-flight table coupled to `WirePageSlotPool`.
 *
 * Invariants:
 * - Every `WireFlight` owns exactly one wire slot until its settled waiters
 *   invoke `finish()` after synchronous post-RPC state updates; joining an
 *   active flight consumes 0 extra slots.
 * - `#flights` tracks only already-admitted wire-active flights (never queued
 *   waiters), so joining an active flight can never deadlock.
 * - Queued continuation waiters (`generationText !== undefined`) coalesce onto
 *   compatible newly launched flights without consuming a second wire slot.
 */
export class WireFlightPool<T> {
  readonly #slots: WirePageSlotPool
  /** Joinable, non-aborted wire-active fetches keyed by `${directoryIdText}#${pageIndex}`. */
  readonly #flights = new Map<string, WireFlight<T>>()
  /** All unsettled wire fetches, including detached aborted flights pending close cleanup. */
  readonly #pendingFlights = new Set<WireFlight<T>>()
  /** Waiters parked in `#slots` indexed by flight key for continuation coalescing. */
  readonly #queuedByKey = new Map<string, Set<QueuedFlightWaiter<T>>>()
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

  async acquirePrimary(signal: AbortSignal): Promise<() => void> {
    const release = await this.#slots.acquire('primary', signal)
    if (this.#closed || signal.aborted) {
      release()
      signal.throwIfAborted()
      throw new CatalogClientError('Catalog client is closed')
    }
    return release
  }

  activeFlight(key: string, generationText: string | undefined): WireFlight<T> | undefined {
    const flight = this.#flights.get(key)
    if (flight === undefined || this.#closed || flight.controller.signal.aborted) {
      return undefined
    }
    if (!generationsCompatible(generationText, flight.generationText)) {
      return undefined
    }
    return flight
  }

  joinActive(
    key: string,
    generationText: string | undefined,
    signal: AbortSignal | undefined,
  ): Promise<SettledFlightValue<T>> | undefined {
    const existing = this.activeFlight(key, generationText)
    return existing === undefined ? undefined : this.awaitFlight(existing, signal)
  }

  async acquireOrJoin(
    key: string,
    generationText: string | undefined,
    priority: WireSlotPriority,
    signal: AbortSignal,
    isEligible: () => boolean = () => true,
  ): Promise<WireFlightAdmission<T>> {
    if (generationText === undefined) {
      const releaseSlot = await this.#slots.acquire(priority, signal)
      if (this.#closed || signal.aborted) {
        releaseSlot()
        signal.throwIfAborted()
        throw new CatalogClientError('Catalog client is closed')
      }
      return { kind: 'admitted', releaseSlot }
    }
    const acquireController = new AbortController()
    const unlinkCaller = linkAbort(signal, acquireController)
    let joined: { readonly flight: WireFlight<T>; readonly releaseWaiter: () => void } | undefined
    const waiter: QueuedFlightWaiter<T> = {
      generationText,
      adopt: (flight) => {
        if (this.#closed || signal.aborted || !isEligible()) return false
        if (!generationsCompatible(generationText, flight.generationText)) return false
        const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
        joined = { flight, releaseWaiter }
        acquireController.abort(new DOMException('Coalesced onto active catalog flight', 'AbortError'))
        return true
      },
    }
    this.#addQueuedWaiter(key, waiter)
    try {
      const releaseSlot = await this.#slots.acquire(priority, acquireController.signal)
      if (joined !== undefined) {
        releaseSlot()
        return { kind: 'joined', ...joined }
      }
      if (this.#closed || signal.aborted) {
        releaseSlot()
        signal.throwIfAborted()
        throw new CatalogClientError('Catalog client is closed')
      }
      return { kind: 'admitted', releaseSlot }
    } catch (error) {
      if (joined !== undefined) {
        if (signal.aborted) {
          joined.releaseWaiter()
          signal.throwIfAborted()
        }
        return { kind: 'joined', ...joined }
      }
      throw error
    } finally {
      this.#removeQueuedWaiter(key, waiter)
      unlinkCaller()
    }
  }

  launchAndAwait(
    key: string,
    generationText: string | undefined,
    releaseWireSlot: () => void,
    signal: AbortSignal | undefined,
    execute: (flightSignal: AbortSignal, releaseSlot: () => void) => Promise<T>,
  ): Promise<SettledFlightValue<T>> {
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
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    this.#pendingFlights.add(flight)
    const promise = execute(controller.signal, releaseWireSlot).finally(() => {
      flight.settled = true
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingFlights.delete(flight)
      if (flight.waiters === 0) {
        flight.releaseWireSlot()
      }
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight = Object.assign(flight, { promise })
    if (!this.#closed && !controller.signal.aborted) {
      this.#flights.set(key, activeFlight)
      this.#coalesceQueuedWaiters(activeFlight)
    }
    return this.awaitReserved(activeFlight, signal, releaseWaiter)
  }

  awaitFlight(
    flight: WireFlight<T>,
    signal: AbortSignal | undefined,
  ): Promise<SettledFlightValue<T>> {
    if (signal?.aborted) {
      if (flight.waiters === 0) {
        this.#detachAndAbortFlight(flight)
      }
      return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    return this.awaitReserved(flight, signal, releaseWaiter)
  }

  async awaitReserved(
    flight: WireFlight<T>,
    signal: AbortSignal | undefined,
    releaseWaiter: () => void,
  ): Promise<SettledFlightValue<T>> {
    try {
      const value = await awaitWithAbort(flight.promise, signal)
      return { value, finish: releaseWaiter }
    } catch (error) {
      releaseWaiter()
      throw error
    }
  }

  beginClose(reason: unknown): void {
    this.#closed = true
    this.#queuedByKey.clear()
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

  #addQueuedWaiter(key: string, waiter: QueuedFlightWaiter<T>): void {
    let waiters = this.#queuedByKey.get(key)
    if (waiters === undefined) {
      waiters = new Set()
      this.#queuedByKey.set(key, waiters)
    }
    waiters.add(waiter)
  }

  #removeQueuedWaiter(key: string, waiter: QueuedFlightWaiter<T>): void {
    const waiters = this.#queuedByKey.get(key)
    if (waiters === undefined) return
    waiters.delete(waiter)
    if (waiters.size === 0) {
      this.#queuedByKey.delete(key)
    }
  }

  #coalesceQueuedWaiters(flight: WireFlight<T>): void {
    // Only coalesce generation-pinned continuation flights (never page 0), so
    // queued page-0 retries preserve explicitRetry backoff and queue order.
    if (flight.generationText === undefined) return
    const waiters = this.#queuedByKey.get(flight.key)
    if (waiters === undefined || waiters.size === 0) return
    for (const waiter of [...waiters]) {
      if (flight.controller.signal.aborted || this.#closed) return
      if (waiter.adopt(flight)) {
        this.#removeQueuedWaiter(flight.key, waiter)
      }
    }
  }

  #releaseFlightWaiter(flight: WireFlight<T>): void {
    flight.waiters -= 1
    if (flight.waiters === 0) {
      if (flight.settled) {
        flight.releaseWireSlot()
      } else {
        this.#detachAndAbortFlight(flight)
      }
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

function linkAbort(source: AbortSignal, target: AbortController): () => void {
  if (source.aborted) {
    target.abort(source.reason ?? new DOMException('Operation aborted', 'AbortError'))
    return () => undefined
  }
  const onAbort = () => {
    target.abort(source.reason ?? new DOMException('Operation aborted', 'AbortError'))
  }
  source.addEventListener('abort', onAbort, { once: true })
  return () => source.removeEventListener('abort', onAbort)
}
