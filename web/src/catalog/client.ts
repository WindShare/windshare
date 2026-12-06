import type { CatalogBrowseCacheLimits } from './browse-cache'
import {
  CatalogBrowseCoordinator,
  type CatalogBrowseSession,
} from './browse-cursor'
import {
  CatalogDirectoryScanner,
  type CatalogScanOptions,
  type CatalogScanPageVisitor,
} from './directory-scan'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgressListener,
} from './errors'
import { runBoundedPagePipeline } from './page-pipeline'
import {
  MemoryCatalogPageStore,
  type CatalogDirectoryStaging,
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
  ShareDescriptor,
} from './records'
import {
  CatalogClientRuntime,
  identityText,
  requireNonNegativePageIndex,
} from './runtime'

export { type CatalogBrowseSession } from './browse-cursor'
export {
  CatalogClientError,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
export type {
  CatalogScanAction,
  CatalogScanOptions,
  CatalogScanPageVisitor,
} from './directory-scan'
export { MAXIMUM_CATALOG_SPOOL_BYTES, MAXIMUM_DIRECTORY_PAGES } from './page-validator'
export { MAXIMUM_CONCURRENT_DIRECTORY_LOADS } from './runtime'

export interface CatalogClientOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store?: CatalogPageStore
  readonly now?: () => number
  /**
   * Bounds concurrent primary directory operations (`loadDirectory` and
   * on-demand `browsePage`, queuing fairly when full) and sets the
   * page-pipeline window budget (`speculativeLimit = limit - 1` when
   * `limit > 2`). Primary page fetches bypass speculative throttling for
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

/**
 * Coordinates two orthogonal catalog access modes over one authenticated session:
 * - `loadDirectory` / `page` / `pages` / `entries`: full-directory verification
 *   and atomic transaction staging into `CatalogPageStore` for transfers.
 * - `browsePage` / `prefetchPage`: on-demand forward cursor fetches backed by
 *   a bounded LRU browse cache so wide directories render page 0 in 1 RTT
 *   without pinning uncommitted prefixes into the transfer budget.
 */
export class CatalogClient {
  readonly #runtime: CatalogClientRuntime
  readonly #browse: CatalogBrowseCoordinator
  readonly #scanner: CatalogDirectoryScanner
  /** Joinable, non-aborted active full-directory loads keyed by directoryIdText. */
  readonly #inflight = new Map<string, DirectoryLoadCall>()
  /** All unsettled load promises, including detached aborted calls pending cleanup. */
  readonly #pendingCleanup = new Set<Promise<unknown>>()

  constructor(options: CatalogClientOptions) {
    this.#runtime = new CatalogClientRuntime({
      descriptor: options.descriptor,
      operations: options.operations,
      store: options.store ?? new MemoryCatalogPageStore(),
      ...(options.now === undefined ? {} : { now: options.now }),
      ...(options.maximumConcurrentLoads === undefined ? {} : { maximumConcurrentLoads: options.maximumConcurrentLoads }),
      ...(options.browseCacheLimits === undefined ? {} : { browseCacheLimits: options.browseCacheLimits }),
    })
    this.#browse = new CatalogBrowseCoordinator(this.#runtime)
    this.#scanner = new CatalogDirectoryScanner(this.#runtime)
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: CatalogRequestOptions = {},
  ): Promise<CommittedDirectory> {
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = this.#runtime.store.loadDirectory(directoryIdText)
    if (committed !== undefined) {
      this.#runtime.invalidateDirectory(directoryIdText)
      return committed
    }
    const explicitRetry = options.explicitRetry ?? false
    this.#runtime.checkCachedFailure(directoryIdText, explicitRetry)

    let call = this.#inflight.get(directoryIdText)
    if (call !== undefined && call.controller.signal.aborted) {
      call = undefined
    }
    if (call === undefined) {
      const controller = new AbortController()
      const created: DirectoryLoadCall = {
        controller,
        promise: Promise.resolve() as unknown as Promise<CommittedDirectory>,
        waiters: 0,
      }
      const promise = this.#loadRemote(
        directoryId.slice(),
        directoryIdText,
        explicitRetry,
        controller.signal,
      ).finally(() => {
        if (this.#inflight.get(directoryIdText) === created) {
          this.#inflight.delete(directoryIdText)
        }
        this.#pendingCleanup.delete(promise)
      })
      promise.catch(() => undefined)
      this.#pendingCleanup.add(promise)
      call = Object.assign(created, { promise })
      this.#inflight.set(directoryIdText, call)
    }
    call.waiters += 1
    try {
      return await awaitWithAbort(call.promise, options.signal)
    } finally {
      call.waiters -= 1
      if (call.waiters === 0) {
        if (this.#inflight.get(directoryIdText) === call) {
          this.#inflight.delete(directoryIdText)
        }
        if (!call.controller.signal.aborted) {
          call.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
        }
      }
    }
  }

  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#browse.browsePage(directoryId.slice(), directoryIdText, pageIndex, options)
  }

  /**
   * Creates an isolated, single-slot interactive browse session with explicit
   * in-flight prefetch adoption and unified cancellation.
   */
  createBrowseSession(): CatalogBrowseSession {
    return this.#browse.createSession()
  }

  /**
   * Synchronously checks both committed transfer storage and the browse LRU
   * without I/O or LRU mutation so UI navigation avoids loading flashes.
   */
  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined {
    if (this.#runtime.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#runtime.peekCachedPage(directoryIdText, pageIndex)
  }

  /**
   * Synchronously returns all verified in-memory pages currently cached for a
   * directory across committed transfer storage and the browse LRU, in ascending
   * pageIndex order without I/O or LRU mutation.
   */
  peekCachedPages(directoryId: Uint8Array): readonly CatalogPage[] {
    if (this.#runtime.closed) return Object.freeze([])
    const directoryIdText = identityText(directoryId, 'directory ID')
    return this.#runtime.peekCachedPages(directoryIdText)
  }

  /**
   * Refreshes browse LRU recency for an already-cached uncommitted page without
   * I/O or eviction so actively referenced ancestor pages stay hot.
   */
  touchCachedPage(directoryId: Uint8Array, pageIndex: number): void {
    if (this.#runtime.closed) return
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    this.#runtime.touchCachedPage(directoryIdText, pageIndex)
  }

  /**
   * Streams authenticated pages for a directory in ascending pageIndex order
   * using bounded pipelining without populating the browse LRU with unrelated
   * scan pages. Callers explicitly opt in per page to retain matched pages.
   */
  scanDirectory(
    directoryId: Uint8Array,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    return this.#scanner.scanDirectory(directoryId.slice(), directoryIdText, onPage, options)
  }

  prefetchPage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: { readonly signal?: AbortSignal } = {},
  ): Promise<void> {
    if (this.#runtime.closed || options.signal?.aborted) return Promise.resolve()
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#browse.prefetchPage(directoryId.slice(), directoryIdText, pageIndex, options.signal)
  }

  async *pages(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogPage> {
    this.#runtime.requireOpen()
    signal?.throwIfAborted()
    for (let pageIndex = 0; pageIndex < directory.pageCount; pageIndex += 1) {
      yield this.#runtime.loadCommittedPage(directory, pageIndex, signal)
    }
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    return this.#runtime.subscribeScanProgress(listener)
  }

  async page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    return this.#runtime.loadCommittedPage(directory, pageIndex, signal)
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
    const reason = new DOMException('Catalog client closed', 'AbortError')
    if (!this.#runtime.beginClose(reason)) return
    const loadCalls = [...this.#inflight.values()]
    this.#inflight.clear()
    for (const call of loadCalls) {
      if (!call.controller.signal.aborted) {
        call.controller.abort(reason)
      }
    }
    const pending: Promise<unknown>[] = [
      ...this.#pendingCleanup,
      ...this.#browse.abortAndCollectPending(reason),
      ...this.#scanner.abortAndCollectPending(reason),
    ]
    this.#runtime.finishClose(pending)
  }

  async #loadRemote(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    const releaseBudget = await this.#runtime.acquirePrimaryBudget('load', signal)
    try {
      this.#runtime.requireOpen()
      signal.throwIfAborted()
      const committed = this.#runtime.store.loadDirectory(directoryIdText)
      if (committed !== undefined) {
        this.#runtime.invalidateDirectory(directoryIdText)
        return committed
      }
      this.#runtime.checkCachedFailure(directoryIdText, explicitRetry)
      const staging = this.#runtime.store.begin(directoryIdText)
      try {
        try {
          return await this.#stageAndCommitDirectory(
            staging,
            directoryId,
            directoryIdText,
            explicitRetry,
            signal,
          )
        } catch (error) {
          if (error instanceof CatalogProtocolViolation) {
            this.#runtime.invalidateDirectory(directoryIdText)
            return await this.#runtime.failProtocol(error.reason)
          }
          throw error
        }
      } catch (error) {
        this.#cleanupFailedLoad(staging, directoryIdText, error)
        throw error
      }
    } finally {
      releaseBudget()
    }
  }

  async #stageAndCommitDirectory(
    staging: CatalogDirectoryStaging,
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    const validator = new DirectoryPageChainValidator({
      syntheticRootId: this.#runtime.descriptor.syntheticRootId,
      checkPageUniqueness: false,
    })
    let terminalPage: CatalogPage | undefined
    const acceptPage = (page: CatalogPage): void => {
      signal.throwIfAborted()
      this.#acceptWithValidator(validator, page)
      this.#runtime.stageAuthenticatedPage(staging, page, signal)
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
        slots: this.#runtime.pageSlots,
        signal,
        fetchPage: (pageIndex, workerSignal) =>
          this.#runtime.fetchAndDecodePage({ directoryId, generation, pageIndex }, workerSignal),
        consumePage: async (_pageIndex, opened) => {
          signal.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(
              new CatalogClientError('Unexpected directory failure on continuation page'),
            )
          }
          acceptPage(opened.page)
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
    this.#runtime.commitDirectory(staging, committed)
    return committed
  }

  async #stageInitialLoadPages(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
    acceptPage: (page: CatalogPage) => void,
  ): Promise<{ readonly firstPage: CatalogPage; readonly nextPageIndex: number }> {
    const cachedPrefix = explicitRetry ? undefined : this.#runtime.browseCache.contiguousPrefix(directoryIdText)
    if (cachedPrefix !== undefined && cachedPrefix.length > 0) {
      for (const cachedPage of cachedPrefix) {
        acceptPage(cachedPage)
      }
      this.#runtime.clearSupersededFailure(directoryIdText)
      return { firstPage: cachedPrefix[0]!, nextPageIndex: cachedPrefix.length }
    }
    const firstPage = await this.#fetchFirstPageForLoad(directoryId, signal)
    acceptPage(firstPage)
    // Clear any superseded retryable failure only after an authenticated page 0
    // passes validation and staging, matching browsePage's post-validation semantics.
    this.#runtime.clearSupersededFailure(directoryIdText)
    return { firstPage, nextPageIndex: 1 }
  }

  #cleanupFailedLoad(
    staging: CatalogDirectoryStaging,
    directoryIdText: string,
    error: unknown,
  ): void {
    staging.abort()
    if (error instanceof DirectoryFailureError) {
      this.#runtime.recordDirectoryFailure(directoryIdText, error.failure, () => true)
    }
  }

  async #fetchFirstPageForLoad(
    directoryId: Uint8Array<ArrayBuffer>,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    const releaseFirstSlot = this.#runtime.pageSlots.acquirePrimary()
    let first: CatalogObject
    try {
      first = await this.#runtime.fetchAndDecodePage({ directoryId, pageIndex: 0 }, signal)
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
}
