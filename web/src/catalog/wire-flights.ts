import { awaitWithAbort, CatalogClientError } from './errors'
import { WirePageSlotPool, type WireSlotPriority } from './page-pipeline'

const NEVER_ABORTED_SIGNAL = new AbortController().signal

export interface WireFlight<T> {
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
  ): Promise<T> | undefined {
    const existing = this.activeFlight(key, generationText)
    return existing === undefined ? undefined : this.awaitFlight(existing, signal)
  }

  launchAndAwait(
    key: string,
    generationText: string | undefined,
    releaseWireSlot: () => void,
    signal: AbortSignal | undefined,
    execute: (flightSignal: AbortSignal, releaseSlot: () => void) => Promise<T>,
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
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    this.#pendingFlights.add(flight)
    const promise = execute(controller.signal, releaseWireSlot).finally(() => {
      flight.settled = true
      if (this.#flights.get(key) === flight) {
        this.#flights.delete(key)
      }
      this.#pendingFlights.delete(flight)
      flight.releaseWireSlot()
    })
    // Prevent unhandled rejections if the sole waiter aborts before rejection settles.
    promise.catch(() => undefined)
    const activeFlight = Object.assign(flight, { promise })
    if (!this.#closed && !controller.signal.aborted) {
      this.#flights.set(key, activeFlight)
    }
    return this.#awaitReserved(activeFlight, signal, releaseWaiter)
  }

  awaitFlight(
    flight: WireFlight<T>,
    signal: AbortSignal | undefined,
  ): Promise<T> {
    if (signal?.aborted) {
      if (flight.waiters === 0 && !flight.settled) {
        this.#detachAndAbortFlight(flight)
      }
      return Promise.reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    }
    const releaseWaiter = this.#reserveFlightWaiter(flight, signal)
    return this.#awaitReserved(flight, signal, releaseWaiter)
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
