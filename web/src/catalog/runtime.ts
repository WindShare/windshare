import { encodeBase64Url } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
import { CatalogPageSlotPool } from './page-pipeline'
import {
  CatalogPageStoreError,
  type CachedDirectoryFailure,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogObject,
  type CatalogPage,
  type CatalogPageRequest,
  type DirectoryFailure,
  type ShareDescriptor,
} from './records'

export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

export interface CatalogRuntimeOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly storageIdentity?: string
  readonly now?: () => number
  readonly maximumConcurrentLoads?: number
}

/**
 * Shared low-level runtime for both full-directory commits (`CatalogClient`)
 * and on-demand page browsing (`CatalogBrowseCoordinator`). Owns transport
 * decoding, unified primary/speculative concurrency admission, directory-scoped
 * store locking, and failure persistence so upper layers form a clean DAG.
 */
export class CatalogClientRuntime {
  readonly descriptor: ShareDescriptor
  readonly store: CatalogPageStore
  readonly pageSlots: CatalogPageSlotPool
  readonly maximumConcurrentLoads: number
  readonly #operations: CatalogOperationClient
  readonly #storageIdentity: string
  readonly #now: () => number
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  readonly #lifetime = new AbortController()
  #activePrimaryBudget = 0
  #closed = false

  constructor(options: CatalogRuntimeOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    this.descriptor = options.descriptor
    this.store = options.store
    this.maximumConcurrentLoads = maximum
    this.pageSlots = new CatalogPageSlotPool(maximum)
    this.#operations = options.operations
    this.#storageIdentity = options.storageIdentity ?? options.descriptor.shareInstanceId
    this.#now = options.now ?? (() => Date.now())
  }

  get closed(): boolean {
    return this.#closed
  }

  get lifetimeSignal(): AbortSignal {
    return this.#lifetime.signal
  }

  requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  /** Reserves one primary directory-level concurrency budget unit (for loadDirectory). */
  claimPrimaryBudget(): () => void {
    if (this.#activePrimaryBudget >= this.maximumConcurrentLoads) {
      throw new CatalogClientError('Catalog directory-load budget is exhausted')
    }
    this.#activePrimaryBudget += 1
    let released = false
    return () => {
      if (released) return
      released = true
      this.#activePrimaryBudget = Math.max(0, this.#activePrimaryBudget - 1)
    }
  }

  /** Reserves both a primary budget unit and a primary page slot (for on-demand browsePage). */
  acquirePrimaryPageFetch(): () => void {
    const releaseBudget = this.claimPrimaryBudget()
    const releaseSlot = this.pageSlots.acquirePrimary()
    let released = false
    return () => {
      if (released) return
      released = true
      releaseSlot()
      releaseBudget()
    }
  }

  /** Non-blocking speculative reservation that yields whenever primary or pipeline traffic is busy. */
  tryAcquireSpeculativePageFetch(activeSpeculativeFetches: number): (() => void) | undefined {
    if (this.#activePrimaryBudget + activeSpeculativeFetches >= this.maximumConcurrentLoads) {
      return undefined
    }
    return this.pageSlots.tryAcquireSpeculative()
  }

  async loadCommittedPage(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    this.requireOpen()
    signal?.throwIfAborted()
    if (!Number.isSafeInteger(pageIndex) || pageIndex < 0 || pageIndex >= directory.pageCount) {
      throw new RangeError('Catalog page index is outside the committed directory')
    }
    const page = await this.store.loadPage(directory, pageIndex)
    this.requireOpen()
    signal?.throwIfAborted()
    if (page === undefined) {
      throw new CatalogClientError('Committed catalog directory is missing a page')
    }
    return page
  }

  async loadCommittedPageById(
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<CatalogPage | undefined> {
    const committed = await this.store.loadDirectory(directoryIdText)
    this.requireOpen()
    signal?.throwIfAborted()
    if (committed === undefined) return undefined
    return this.loadCommittedPage(committed, pageIndex, signal)
  }

  admitRetry(cached: CachedDirectoryFailure, explicitRetry: boolean): void {
    if (
      !cached.failure.retryable ||
      !explicitRetry ||
      cached.retryAtMilliseconds === null ||
      this.#now() < cached.retryAtMilliseconds
    ) {
      throw new DirectoryFailureError(cached.failure)
    }
  }

  cachedFailure(failure: DirectoryFailure): CachedDirectoryFailure {
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    return Object.freeze({ failure, retryAtMilliseconds })
  }

  async publishVerifiedBrowsePage(
    directoryIdText: string,
    shouldPublish: () => boolean,
    recordPage: () => void,
  ): Promise<void> {
    if (this.#closed || !shouldPublish()) return
    try {
      // Serialize only local failure-table and browse-cache transitions, never
      // waiting on loadDirectory()'s multi-page network store lock.
      await this.withDirectoryStateLock(directoryIdText, this.#lifetime.signal, async () => {
        if (this.#closed || !shouldPublish()) return
        const cachedFailure = await this.store.loadFailure(directoryIdText)
        if (this.#closed || !shouldPublish()) return
        if (cachedFailure !== undefined) {
          const committed = await this.store.loadDirectory(directoryIdText)
          if (this.#closed || !shouldPublish()) return
          if (committed === undefined) {
            await this.store.clearFailure(directoryIdText)
            if (this.#closed || !shouldPublish()) return
          }
        }
        recordPage()
      })
    } catch (error) {
      if (this.#closed && this.#lifetime.signal.aborted) return
      throw error
    }
  }

  async persistBrowseFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
    cause: unknown,
    shouldPersist: () => boolean,
    invalidateBrowse: () => void,
  ): Promise<void> {
    if (this.#closed || !shouldPersist()) return
    const cached = this.cachedFailure(failure)
    try {
      // Bound lock acquisition to the client lifetime so close() cannot stall on a
      // concurrent full-directory load holding the same store lock. Acquire the
      // store lock before the state lock to keep a strict deadlock-free hierarchy.
      await this.withDirectoryStoreLock(directoryIdText, this.#lifetime.signal, async () => {
        if (this.#closed || !shouldPersist()) return
        await this.#persistFailureUnderStateLock(
          directoryIdText,
          cached,
          cause,
          shouldPersist,
          invalidateBrowse,
        )
      })
    } catch (error) {
      if (this.#closed && this.#lifetime.signal.aborted) return
      throw error
    }
  }

  async persistLoadFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
    cause: unknown,
    invalidateBrowse: () => void,
  ): Promise<void> {
    if (this.#closed) return
    const cached = this.cachedFailure(failure)
    try {
      await this.#persistFailureUnderStateLock(
        directoryIdText,
        cached,
        cause,
        () => true,
        invalidateBrowse,
      )
    } catch (error) {
      if (this.#closed && this.#lifetime.signal.aborted) return
      throw error
    }
  }

  async #persistFailureUnderStateLock(
    directoryIdText: string,
    cached: CachedDirectoryFailure,
    cause: unknown,
    shouldPersist: () => boolean,
    invalidateBrowse: () => void,
  ): Promise<void> {
    await this.withDirectoryStateLock(directoryIdText, this.#lifetime.signal, async () => {
      if (this.#closed || !shouldPersist()) return
      const committed = await this.store.loadDirectory(directoryIdText)
      if (committed !== undefined || this.#closed || !shouldPersist()) return
      invalidateBrowse()
      await this.store.storeFailure(cached).catch((persistenceError: unknown) => {
        throw new AggregateError(
          [cause, persistenceError],
          'Authenticated directory failure could not be persisted',
          { cause },
        )
      })
    })
  }

  async fetchAndDecodePage(
    request: CatalogPageRequest,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    const payload = await this.#operations.fetchPage(
      request,
      signal,
      (progress) => this.#publishScanProgress(progress),
    )
    signal.throwIfAborted()
    if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog payload exceeded its spool admission'),
      )
    }
    try {
      const opened = await decodeCatalogPayload(payload, this.descriptor, request)
      signal.throwIfAborted()
      return opened
    } catch (error) {
      signal.throwIfAborted()
      if (error instanceof CborError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
  }

  async stageAuthenticatedPage(page: CatalogPage, signal: AbortSignal): Promise<void> {
    try {
      await this.store.stage(page)
    } catch (error) {
      if (
        error instanceof CatalogPageStoreError &&
        error.kind === 'authenticated-ownership'
      ) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
    signal.throwIfAborted()
  }

  async failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  withDirectoryStoreLock<T>(
    directoryIdText: string,
    signal: AbortSignal,
    operation: () => Promise<T>,
  ): Promise<T> {
    const lockIdentity = JSON.stringify([
      'windshare:v2:catalog',
      this.#storageIdentity,
      directoryIdText,
    ])
    return withCatalogLoadLock(lockIdentity, signal, operation)
  }

  /**
   * Short-lived lock for local failure-record and browse-cache state transitions.
   * Never held across network I/O so on-demand browsing cannot stall behind a
   * concurrent multi-page loadDirectory() holding withDirectoryStoreLock().
   */
  withDirectoryStateLock<T>(
    directoryIdText: string,
    signal: AbortSignal,
    operation: () => Promise<T>,
  ): Promise<T> {
    const lockIdentity = JSON.stringify([
      'windshare:v2:catalog:state',
      this.#storageIdentity,
      directoryIdText,
    ])
    return withCatalogLoadLock(lockIdentity, signal, operation)
  }

  beginClose(reason: unknown): boolean {
    if (this.#closed) return false
    this.#closed = true
    this.#progressListeners.clear()
    this.#lifetime.abort(reason)
    return true
  }

  finishClose(pending: readonly Promise<unknown>[]): void {
    if (pending.length === 0) {
      this.store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary.
    // Keep storage alive until its eventual completion observes cancellation and
    // removes staged authority; closing the store first would make cleanup fail.
    Promise.allSettled(pending)
      .then(() => this.store.close())
      .catch(() => undefined)
  }

  #publishScanProgress(progress: CatalogScanProgress): void {
    for (const listener of this.#progressListeners) {
      try {
        // Typed arrays remain mutable even inside a frozen object. Each listener
        // receives fresh identities so one UI consumer cannot corrupt another,
        // and listener failures never become authenticated protocol failures.
        listener(Object.freeze({
          directoryId: progress.directoryId.slice(),
          attemptId: progress.attemptId.slice(),
          discoveredEntries: progress.discoveredEntries,
        }))
      } catch {
        // Catalog ownership and operation cleanup are independent of observers.
      }
    }
  }
}

export function identityText(value: Uint8Array, label: string): string {
  if (value.byteLength !== 16 || !value.some((item) => item !== 0)) {
    throw new TypeError(`${label} must be a nonzero 16-byte identity`)
  }
  return encodeBase64Url(value)
}

export function requireNonNegativePageIndex(pageIndex: number): void {
  if (!Number.isSafeInteger(pageIndex) || pageIndex < 0) {
    throw new RangeError('Catalog page index must be a non-negative safe integer')
  }
}

const PROCESS_CATALOG_LOAD_TAILS = new Map<string, Promise<void>>()

export async function withCatalogLoadLock<T>(
  identity: string,
  signal: AbortSignal,
  operation: () => Promise<T>,
): Promise<T> {
  signal.throwIfAborted()
  const previous = PROCESS_CATALOG_LOAD_TAILS.get(identity) ?? Promise.resolve()
  let release!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const tail = previous.catch(() => undefined).then(() => gate)
  PROCESS_CATALOG_LOAD_TAILS.set(identity, tail)
  tail.then(() => {
    if (PROCESS_CATALOG_LOAD_TAILS.get(identity) === tail) {
      PROCESS_CATALOG_LOAD_TAILS.delete(identity)
    }
  }).catch(() => undefined)
  try {
    await awaitWithAbort(previous.catch(() => undefined), signal)
    signal.throwIfAborted()
    return await operation()
  } finally {
    release()
  }
}
