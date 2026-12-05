import { encodeBase64Url } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
import type { CatalogBrowseCacheLimits } from './browse-cache'
import {
  awaitWithAbort,
  CatalogBrowseCoordinator,
  type BrowsedCatalogPage,
  type BrowsePageOptions,
} from './browse-cursor'
import { CatalogPageSlotPool, runBoundedPagePipeline } from './page-pipeline'
import {
  CatalogPageStoreError,
  type CachedDirectoryFailure,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import {
  CatalogPageValidationError,
  DirectoryPageChainValidator,
} from './page-validator'
import type {
  CatalogEntry,
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
  DirectoryFailure,
  ShareDescriptor,
} from './records'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
} from './records'

export type { BrowsedCatalogPage, BrowsePageOptions } from './browse-cursor'
export { MAXIMUM_CATALOG_SPOOL_BYTES, MAXIMUM_DIRECTORY_PAGES } from './page-validator'
export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

export interface CatalogScanProgress {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly attemptId: Uint8Array<ArrayBuffer>
  readonly discoveredEntries: bigint
}

export type CatalogScanProgressListener = (progress: CatalogScanProgress) => void

export interface CatalogOperationClient {
  fetchPage(
    request: CatalogPageRequest,
    signal: AbortSignal,
    onProgress?: CatalogScanProgressListener,
  ): Promise<Uint8Array>
  failProtocol?(reason: unknown): Promise<void>
}

export interface CatalogClientOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly storageIdentity?: string
  readonly now?: () => number
  /**
   * Bounds concurrent directory loads (`loadDirectory` and primary `browsePage`)
   * and sets the page-pipeline window budget (`speculativeLimit = limit - 1`
   * when `limit > 2`). Primary page fetches (page 0, primary browse pages, and
   * actively awaited pipeline head pages) bypass speculative throttling for
   * liveness and single-RTT interactivity, while speculative lookahead pauses.
   */
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
}

interface DirectoryLoadCall {
  readonly controller: AbortController
  readonly promise: Promise<CommittedDirectory>
  waiters: number
}

export class DirectoryFailureError extends Error {
  readonly failure: DirectoryFailure

  constructor(failure: DirectoryFailure) {
    super(`Directory scan failed with authenticated code 0x${failure.code.toString(16)}`)
    this.name = 'DirectoryFailureError'
    this.failure = failure
  }
}

export class CatalogClientError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'CatalogClientError'
  }
}

class CatalogProtocolViolation {
  readonly reason: unknown

  constructor(reason: unknown) {
    this.reason = reason
  }
}

/**
 * Coordinates two orthogonal catalog access modes over one authenticated session:
 * - `loadDirectory` / `page` / `pages` / `entries`: full-directory verification
 *   and atomic transaction staging into `CatalogPageStore` for transfers.
 * - `browsePage` / `prefetchPage`: on-demand forward cursor fetches backed by
 *   a bounded LRU browse cache so wide directories render page 0 in 1 RTT
 *   without pinning uncommitted prefixes into the transfer budget.
 */
export class CatalogClient {
  readonly #descriptor: ShareDescriptor
  readonly #operations: CatalogOperationClient
  readonly #store: CatalogPageStore
  readonly #storageIdentity: string
  readonly #now: () => number
  readonly #maximumConcurrentLoads: number
  readonly #pageSlots: CatalogPageSlotPool
  readonly #browse: CatalogBrowseCoordinator
  readonly #inflight = new Map<string, DirectoryLoadCall>()
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  #closed = false

  constructor(options: CatalogClientOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    this.#descriptor = options.descriptor
    this.#operations = options.operations
    this.#store = options.store
    this.#storageIdentity = options.storageIdentity ?? options.descriptor.shareInstanceId
    this.#now = options.now ?? (() => Date.now())
    this.#maximumConcurrentLoads = maximum
    this.#pageSlots = new CatalogPageSlotPool(maximum)
    this.#browse = new CatalogBrowseCoordinator({
      syntheticRootId: this.#descriptor.syntheticRootId,
      maximumConcurrentLoads: this.#maximumConcurrentLoads,
      pageSlots: this.#pageSlots,
      isClosed: () => this.#closed,
      activeDirectoryLoads: () => this.#inflight.size,
      loadCommittedPage: (directoryIdText, pageIndex, signal) =>
        this.#loadCommittedPageForBrowse(directoryIdText, pageIndex, signal),
      loadFailure: (directoryIdText) => this.#store.loadFailure(directoryIdText),
      admitRetry: (cached, explicitRetry) => this.#admitRetry(cached, explicitRetry),
      fetchAndDecodePage: (request, signal) => this.#fetchAndDecodePage(request, signal),
      failProtocol: (reason) => this.#failProtocol(reason),
      persistFailure: (directoryIdText, failure, cause) =>
        this.#persistBrowseFailure(directoryIdText, failure, cause),
      clearSupersededFailure: (directoryIdText) => this.#clearSupersededFailure(directoryIdText),
      directoryFailureError: (failure) => new DirectoryFailureError(failure),
      clientError: (message, errorOptions) => new CatalogClientError(message, errorOptions),
      isProtocolViolation: (error) => (error instanceof CatalogProtocolViolation ? error : undefined),
      isDirectoryFailure: (error) => (error instanceof DirectoryFailureError ? error.failure : undefined),
    }, options.browseCacheLimits)
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: BrowsePageOptions = {},
  ): Promise<CommittedDirectory> {
    this.#requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = await this.#store.loadDirectory(directoryIdText)
    this.#requireOpen()
    options.signal?.throwIfAborted()
    if (committed !== undefined) return committed
    const explicitRetry = options.explicitRetry ?? false
    const cachedFailure = await this.#store.loadFailure(directoryIdText)
    this.#requireOpen()
    options.signal?.throwIfAborted()
    if (cachedFailure !== undefined) this.#admitRetry(cachedFailure, explicitRetry)

    let call = this.#inflight.get(directoryIdText)
    if (call === undefined) {
      if (this.#inflight.size + this.#browse.activePrimaryFetches >= this.#maximumConcurrentLoads) {
        throw new CatalogClientError('Catalog directory-load budget is exhausted')
      }
      const controller = new AbortController()
      const promise = this.#loadExclusive(
        directoryId.slice(),
        directoryIdText,
        explicitRetry,
        controller.signal,
      )
        .finally(() => this.#inflight.delete(directoryIdText))
      call = { controller, promise, waiters: 0 }
      this.#inflight.set(directoryIdText, call)
    }
    call.waiters += 1
    try {
      return await awaitWithAbort(call.promise, options.signal)
    } finally {
      call.waiters -= 1
      if (call.waiters === 0 && this.#inflight.get(directoryIdText) === call) {
        call.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
      }
    }
  }

  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: BrowsePageOptions = {},
  ): Promise<BrowsedCatalogPage> {
    this.#requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#browse.browsePage(directoryId.slice(), directoryIdText, pageIndex, options)
  }

  prefetchPage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: { readonly signal?: AbortSignal } = {},
  ): Promise<void> {
    if (this.#closed || options.signal?.aborted) return Promise.resolve()
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#browse.prefetchPage(directoryId.slice(), directoryIdText, pageIndex, options.signal)
  }

  async *pages(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogPage> {
    this.#requireOpen()
    signal?.throwIfAborted()
    for (let pageIndex = 0; pageIndex < directory.pageCount; pageIndex += 1) {
      this.#requireOpen()
      signal?.throwIfAborted()
      const page = await this.#store.loadPage(directory, pageIndex)
      this.#requireOpen()
      signal?.throwIfAborted()
      if (page === undefined) {
        throw new CatalogClientError('Committed catalog directory is missing a page')
      }
      yield page
    }
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.#requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  async page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    this.#requireOpen()
    signal?.throwIfAborted()
    if (!Number.isSafeInteger(pageIndex) || pageIndex < 0 || pageIndex >= directory.pageCount) {
      throw new RangeError('Catalog page index is outside the committed directory')
    }
    const page = await this.#store.loadPage(directory, pageIndex)
    this.#requireOpen()
    signal?.throwIfAborted()
    if (page === undefined) {
      throw new CatalogClientError('Committed catalog directory is missing a page')
    }
    return page
  }

  async *entries(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogEntry> {
    for await (const page of this.pages(directory, signal)) {
      for (const entry of page.entries) {
        signal?.throwIfAborted()
        yield entry
      }
    }
  }

  close(): void {
    if (this.#closed) return
    this.#closed = true
    const reason = new DOMException('Catalog client closed', 'AbortError')
    const loadCalls = [...this.#inflight.values()]
    for (const call of loadCalls) {
      call.controller.abort(reason)
    }
    this.#inflight.clear()
    this.#progressListeners.clear()
    const pending: Promise<unknown>[] = [
      ...loadCalls.map((call) => call.promise),
      ...this.#browse.abortAndCollectPending(reason),
    ]
    if (pending.length === 0) {
      this.#store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary.
    // Keep storage alive until its eventual completion observes cancellation and
    // removes staged authority; closing the store first would make cleanup fail.
    Promise.allSettled(pending)
      .then(() => this.#store.close())
      .catch(() => undefined)
  }

  async #loadCommittedPageForBrowse(
    directoryIdText: string,
    pageIndex: number,
    signal: AbortSignal | undefined,
  ): Promise<BrowsedCatalogPage | undefined> {
    const committed = await this.#store.loadDirectory(directoryIdText)
    this.#requireOpen()
    signal?.throwIfAborted()
    if (committed === undefined) return undefined
    const page = await this.page(committed, pageIndex, signal)
    return Object.freeze({ page, omittedCount: committed.omittedCount })
  }

  async #persistBrowseFailure(
    directoryIdText: string,
    failure: DirectoryFailure,
    cause: unknown,
  ): Promise<void> {
    const cached = this.#cachedFailure(failure)
    // Persist an already-authenticated failure even if the caller navigated away.
    await this.#withDirectoryStoreLock(directoryIdText, new AbortController().signal, async () => {
      if (this.#closed) return
      const committed = await this.#store.loadDirectory(directoryIdText)
      if (committed !== undefined || this.#closed) return
      await this.#store.storeFailure(cached).catch((persistenceError: unknown) => {
        throw new AggregateError(
          [cause, persistenceError],
          'Authenticated directory failure could not be persisted',
          { cause },
        )
      })
    })
  }

  async #clearSupersededFailure(directoryIdText: string): Promise<void> {
    await this.#withDirectoryStoreLock(directoryIdText, new AbortController().signal, async () => {
      if (this.#closed) return
      const committed = await this.#store.loadDirectory(directoryIdText)
      if (committed !== undefined || this.#closed) return
      const existingFailure = await this.#store.loadFailure(directoryIdText)
      if (existingFailure === undefined || this.#closed) return
      await this.#store.abort(directoryIdText)
    })
  }

  async #loadRemote(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    await this.#store.begin(directoryIdText)
    signal.throwIfAborted()
    try {
      try {
        return await this.#stageAndCommitDirectory(directoryId, directoryIdText, explicitRetry, signal)
      } catch (error) {
        if (error instanceof CatalogProtocolViolation) {
          this.#browse.deleteDirectory(directoryIdText)
          return await this.#failProtocol(error.reason)
        }
        throw error
      }
    } catch (error) {
      await this.#cleanupFailedLoad(directoryIdText, error)
      throw error
    }
  }

  async #stageAndCommitDirectory(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    const validator = new DirectoryPageChainValidator({
      syntheticRootId: this.#descriptor.syntheticRootId,
      checkUniqueness: false,
    })
    let terminalPage: CatalogPage | undefined
    const acceptPage = async (page: CatalogPage): Promise<void> => {
      signal.throwIfAborted()
      this.#acceptWithValidator(validator, page)
      await this.#stageAuthenticatedPage(page, signal)
      terminalPage = page
    }

    const { firstPage, nextPageIndex } = await this.#stageInitialLoadPages(
      directoryId,
      directoryIdText,
      explicitRetry,
      signal,
      acceptPage,
    )
    const generation = firstPage.generation.slice()
    const expectedPageCount = firstPage.pageCount
    if (nextPageIndex < expectedPageCount) {
      await runBoundedPagePipeline({
        pageCount: expectedPageCount,
        startPageIndex: nextPageIndex,
        slots: this.#pageSlots,
        signal,
        fetchPage: (pageIndex, workerSignal) =>
          this.#fetchAndDecodePage({ directoryId, generation, pageIndex }, workerSignal),
        consumePage: async (_pageIndex, opened) => {
          signal.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(
              new CatalogClientError('Unexpected directory failure on continuation page'),
            )
          }
          await acceptPage(opened.page)
        },
      })
    }
    if (terminalPage === undefined || !terminalPage.terminal) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory has no terminal page within its limit'),
      )
    }
    const committed = Object.freeze({
      directoryIdText,
      generationText: terminalPage.generationText,
      directoryId: terminalPage.directoryId.slice(),
      generation: terminalPage.generation.slice(),
      pageCount: expectedPageCount,
      entryCount: validator.entryCount,
      omittedCount: terminalPage.omittedCount,
      terminalCommitment: terminalPage.objectCommitment.slice(),
    })
    signal.throwIfAborted()
    await this.#store.commit(committed)
    // Store now owns every page for this generation; release duplicate browse copies.
    this.#browse.deleteDirectory(directoryIdText)
    // Commit publishes the directory to every receiver sharing this store.
    // A late cancellation may stop this caller, but must not revoke pages
    // another receiver can already have observed through the committed handle.
    return committed
  }

  async #stageInitialLoadPages(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
    acceptPage: (page: CatalogPage) => Promise<void>,
  ): Promise<{ readonly firstPage: CatalogPage; readonly nextPageIndex: number }> {
    const cachedPrefix = explicitRetry ? undefined : this.#browse.contiguousPrefix(directoryIdText)
    if (cachedPrefix !== undefined && cachedPrefix.length > 0) {
      for (const cachedPage of cachedPrefix) {
        await acceptPage(cachedPage)
      }
      return { firstPage: cachedPrefix[0]!, nextPageIndex: cachedPrefix.length }
    }
    const firstPage = await this.#fetchFirstPageForLoad(directoryId, signal)
    await acceptPage(firstPage)
    return { firstPage, nextPageIndex: 1 }
  }

  async #cleanupFailedLoad(directoryIdText: string, error: unknown): Promise<void> {
    if (error instanceof DirectoryFailureError) {
      this.#browse.deleteDirectory(directoryIdText)
      const cached = this.#cachedFailure(error.failure)
      await this.#store.storeFailure(cached).catch((persistenceError: unknown) => {
        throw new AggregateError(
          [error, persistenceError],
          'Authenticated directory failure could not be persisted',
          { cause: error },
        )
      })
      return
    }
    await this.#store.abort(directoryIdText).catch((cleanupError: unknown) => {
      throw new AggregateError([error, cleanupError], 'Catalog failure and staging cleanup failed', { cause: error })
    })
  }

  async #fetchFirstPageForLoad(
    directoryId: Uint8Array<ArrayBuffer>,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    const releaseFirstSlot = this.#pageSlots.acquirePrimary()
    let first: CatalogObject
    try {
      first = await this.#fetchAndDecodePage({ directoryId, pageIndex: 0 }, signal)
    } finally {
      releaseFirstSlot()
    }
    signal.throwIfAborted()
    if (first.kind === 'failure') {
      throw new DirectoryFailureError(first.failure)
    }
    return first.page
  }

  #acceptWithValidator(validator: DirectoryPageChainValidator, page: CatalogPage): void {
    try {
      validator.accept(page)
    } catch (error) {
      if (error instanceof CatalogPageValidationError) {
        throw new CatalogProtocolViolation(new CatalogClientError(error.message, { cause: error }))
      }
      throw error
    }
  }

  async #fetchAndDecodePage(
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
      const opened = await decodeCatalogPayload(payload, this.#descriptor, request)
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

  async #stageAuthenticatedPage(page: CatalogPage, signal: AbortSignal): Promise<void> {
    try {
      await this.#store.stage(page)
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

  async #loadExclusive(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    return this.#withDirectoryStoreLock(directoryIdText, signal, async () => {
      this.#requireOpen()
      signal.throwIfAborted()
      // Another receiver may have committed while this tab waited for the
      // capability-scoped directory lock.
      const committed = await this.#store.loadDirectory(directoryIdText)
      signal.throwIfAborted()
      if (committed !== undefined) return committed
      const cachedFailure = await this.#store.loadFailure(directoryIdText)
      signal.throwIfAborted()
      if (cachedFailure !== undefined) this.#admitRetry(cachedFailure, explicitRetry)
      return this.#loadRemote(directoryId, directoryIdText, explicitRetry, signal)
    })
  }

  #withDirectoryStoreLock<T>(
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

  #admitRetry(cached: CachedDirectoryFailure, explicitRetry: boolean): void {
    if (
      !cached.failure.retryable ||
      !explicitRetry ||
      cached.retryAtMilliseconds === null ||
      this.#now() < cached.retryAtMilliseconds
    ) {
      throw new DirectoryFailureError(cached.failure)
    }
  }

  #cachedFailure(failure: DirectoryFailure): CachedDirectoryFailure {
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    return Object.freeze({ failure, retryAtMilliseconds })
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

  async #failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  #requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
  }
}

function identityText(value: Uint8Array, label: string): string {
  if (value.byteLength !== 16 || !value.some((item) => item !== 0)) {
    throw new TypeError(`${label} must be a nonzero 16-byte identity`)
  }
  return encodeBase64Url(value)
}

function requireNonNegativePageIndex(pageIndex: number): void {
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
