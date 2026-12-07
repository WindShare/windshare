import type { CatalogBrowseCacheLimits } from './browse-cache'
import {
  CatalogBrowseCoordinator,
  type CatalogBrowseSession,
} from './browse-session'
import {
  streamDirectoryPages,
  streamDirectoryPagesUnordered,
  type CatalogScanOptions,
  type CatalogScanPageVisitor,
} from './directory-scan'
import {
  findDirectoryEntry,
  type CatalogEntryMatch,
} from './entry-lookup'
import {
  awaitWithAbort,
  CatalogProtocolError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgressListener,
} from './errors'
import {
  CatalogPageFetcher,
  identityText,
} from './page-fetcher'
import { runBoundedPagePipeline } from './page-pipeline'
import {
  MemoryCatalogPageStore,
  type CatalogDirectoryStaging,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import { DirectoryPageChainValidator } from './page-validator'
import type {
  CatalogEntry,
  CatalogPage,
  ShareDescriptor,
} from './records'

export { type CatalogBrowseSession } from './browse-session'
export type {
  CatalogScanAction,
  CatalogScanOptions,
  CatalogScanPageVisitor,
} from './directory-scan'
export type { CatalogEntryMatch } from './entry-lookup'
export {
  CatalogClientError,
  CatalogProtocolError,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
export { MAXIMUM_CONCURRENT_DIRECTORY_LOADS } from './page-fetcher'
export { MAXIMUM_CATALOG_SPOOL_BYTES, MAXIMUM_DIRECTORY_PAGES } from './page-validator'

export interface CatalogClientOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store?: CatalogPageStore
  readonly now?: () => number
  /**
   * Bounds concurrent wire `fetchPage` RPCs across `loadDirectory`,
   * `createBrowseSession`, `scanDirectory`, `scanDirectoryUnordered`, and
   * `findEntry` (with interactive browse prioritized fairly per page and
   * speculative lookahead capped at `limit - 1` when `limit > 2`), and caps
   * concurrent `loadDirectory` staging transactions without letting multi-page
   * loads block interactive browsing.
   */
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
}

interface DirectoryLoadCall {
  readonly controller: AbortController
  readonly promise: Promise<CommittedDirectory>
  waiters: number
  /** Active waiters carrying `explicitRetry: true`, evaluated on admission wakeup. */
  explicitRetryWaiters: number
}

/**
 * Coordinates three orthogonal catalog views over one unified
 * `CatalogPageFetcher` (shared per-(dir, page) in-flight deduplication and
 * two-tier page cache):
 * - `loadDirectory` / `page` / `pages` / `entries`: full-directory verification
 *   and atomic commit into pinned transfer storage (`CatalogPageStore`), reusing
 *   all cached uncommitted pages (including non-contiguous pages) and in-flight RPCs.
 * - `createBrowseSession`: isolated interactive forward-cursor browsing backed
 *   by the bounded 16 MiB browse LRU and session-scoped next-page prefetch.
 * - `scanDirectory` / `scanDirectoryUnordered` / `findEntry`: pipelined
 *   streaming reads (non-polluting by default, with optional bounded
 *   browse-cache retention for small directories) — strictly ascending for
 *   ordered consumers and sorted single-entry lookup, or unordered
 *   cached-first for order-independent selection shape probing.
 */
export class CatalogClient {
  readonly #fetcher: CatalogPageFetcher
  readonly #browse: CatalogBrowseCoordinator
  /** Joinable, non-aborted active full-directory loads keyed by directoryIdText. */
  readonly #inflightLoads = new Map<string, DirectoryLoadCall>()
  /** All unsettled load promises, including detached aborted calls pending staging cleanup. */
  readonly #pendingLoadCleanup = new Set<Promise<unknown>>()

  constructor(options: CatalogClientOptions) {
    this.#fetcher = new CatalogPageFetcher({
      descriptor: options.descriptor,
      operations: options.operations,
      store: options.store ?? new MemoryCatalogPageStore(),
      ...(options.now === undefined ? {} : { now: options.now }),
      ...(options.maximumConcurrentLoads === undefined ? {} : { maximumConcurrentLoads: options.maximumConcurrentLoads }),
      ...(options.browseCacheLimits === undefined ? {} : { browseCacheLimits: options.browseCacheLimits }),
    })
    this.#browse = new CatalogBrowseCoordinator(this.#fetcher)
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: CatalogRequestOptions = {},
  ): Promise<CommittedDirectory> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = this.#fetcher.state.store.loadDirectory(directoryIdText)
    if (committed !== undefined) return committed
    const explicitRetry = options.explicitRetry ?? false
    this.#fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

    let call = this.#inflightLoads.get(directoryIdText)
    if (call !== undefined && call.controller.signal.aborted) {
      call = undefined
    }
    if (call === undefined) {
      call = this.#startDirectoryLoad(directoryId.slice(), directoryIdText, explicitRetry)
    } else {
      call.waiters += 1
      if (explicitRetry) call.explicitRetryWaiters += 1
    }
    try {
      return await awaitWithAbort(call.promise, options.signal)
    } finally {
      this.#releaseDirectoryLoadWaiter(directoryIdText, call, explicitRetry)
    }
  }

  /**
   * Creates an isolated, single-slot interactive browse session with explicit
   * in-flight prefetch adoption and unified cancellation.
   */
  createBrowseSession(): CatalogBrowseSession {
    return this.#browse.createSession()
  }

  /**
   * Streams authenticated pages for a directory in strictly ascending
   * `pageIndex` order (`0 .. pageCount - 1`) using bounded pipelining and
   * shared in-flight deduplication. Non-polluting by default unless
   * `options.retainBrowseCacheMaxPages` opts small directories into bounded
   * browse-cache retention.
   */
  async scanDirectory(
    directoryId: Uint8Array,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    await streamDirectoryPages(this.#fetcher, directoryId.slice(), directoryIdText, onPage, options)
  }

  /**
   * Streams authenticated pages for order-independent consumers (such as
   * selection shape probing), delivering already-verified cached pages
   * (including sparse browse LRU pages) first in 0 RTT before fetching missing
   * pages over the network without duplicate `pageIndex` callbacks.
   * Non-polluting by default unless `options.retainBrowseCacheMaxPages` opts
   * small directories into bounded browse-cache retention.
   */
  async scanDirectoryUnordered(
    directoryId: Uint8Array,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    await streamDirectoryPagesUnordered(this.#fetcher, directoryId.slice(), directoryIdText, onPage, options)
  }

  /**
   * Locates a single entry by canonical UTF-8 name under the suite-02
   * single-generation invariant, using 0-RTT committed/cached lookups when
   * determinable and pipelined streaming with matched-page retention otherwise.
   */
  async findEntry(
    directoryId: Uint8Array,
    name: string,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogEntryMatch | undefined> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    return findDirectoryEntry(this.#fetcher, directoryId.slice(), directoryIdText, name, options)
  }

  async *pages(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogPage> {
    this.#fetcher.state.requireOpen()
    signal?.throwIfAborted()
    for (let pageIndex = 0; pageIndex < directory.pageCount; pageIndex += 1) {
      yield this.#fetcher.state.loadCommittedPage(directory, pageIndex, signal)
    }
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    return this.#fetcher.subscribeScanProgress(listener)
  }

  async page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    return this.#fetcher.state.loadCommittedPage(directory, pageIndex, signal)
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
    if (!this.#fetcher.beginClose(reason)) return
    const loadCalls = [...this.#inflightLoads.values()]
    this.#inflightLoads.clear()
    for (const call of loadCalls) {
      if (!call.controller.signal.aborted) {
        call.controller.abort(reason)
      }
    }
    const pending: Promise<unknown>[] = [
      ...this.#pendingLoadCleanup,
      ...this.#fetcher.abortAndCollectPending(reason),
    ]
    this.#fetcher.finishClose(pending)
  }

  #startDirectoryLoad(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
  ): DirectoryLoadCall {
    const controller = new AbortController()
    const created: DirectoryLoadCall = {
      controller,
      promise: Promise.resolve() as unknown as Promise<CommittedDirectory>,
      waiters: 1,
      explicitRetryWaiters: explicitRetry ? 1 : 0,
    }
    const promise = this.#loadRemote(
      directoryId,
      directoryIdText,
      created,
      controller.signal,
    ).finally(() => {
      if (this.#inflightLoads.get(directoryIdText) === created) {
        this.#inflightLoads.delete(directoryIdText)
      }
      this.#pendingLoadCleanup.delete(promise)
    })
    promise.catch(() => undefined)
    this.#pendingLoadCleanup.add(promise)
    const call = Object.assign(created, { promise })
    this.#inflightLoads.set(directoryIdText, call)
    return call
  }

  #releaseDirectoryLoadWaiter(
    directoryIdText: string,
    call: DirectoryLoadCall,
    explicitRetry: boolean,
  ): void {
    call.waiters -= 1
    if (explicitRetry) call.explicitRetryWaiters -= 1
    if (call.waiters === 0) {
      if (this.#inflightLoads.get(directoryIdText) === call) {
        this.#inflightLoads.delete(directoryIdText)
      }
      if (!call.controller.signal.aborted) {
        call.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
      }
    }
  }

  async #loadRemote(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    call: DirectoryLoadCall,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    let releaseGate: (() => void) | undefined
    const tryReserveGate = (): boolean => {
      releaseGate ??= this.#fetcher.tryAcquireDirectoryLoadGate()
      return releaseGate !== undefined
    }
    const ensureGate = async (): Promise<void> => {
      releaseGate ??= this.#fetcher.tryAcquireDirectoryLoadGate()
        ?? await this.#fetcher.acquireDirectoryLoadGate(signal)
    }
    let staging: CatalogDirectoryStaging | undefined
    const ensureStaging = (): CatalogDirectoryStaging => {
      staging ??= this.#fetcher.state.store.begin(directoryIdText)
      return staging
    }
    try {
      this.#fetcher.state.requireOpen()
      signal.throwIfAborted()
      const committed = this.#fetcher.state.store.loadDirectory(directoryIdText)
      if (committed !== undefined) return committed
      try {
        try {
          return await this.#stageAndCommitDirectory(
            directoryId,
            directoryIdText,
            call,
            tryReserveGate,
            ensureGate,
            ensureStaging,
            signal,
          )
        } catch (error) {
          if (error instanceof CatalogProtocolViolation) {
            this.#fetcher.state.invalidateDirectory(directoryIdText)
            return await this.#fetcher.failProtocol(error.reason)
          }
          throw error
        }
      } catch (error) {
        this.#cleanupFailedLoad(staging)
        throw error
      }
    } finally {
      releaseGate?.()
    }
  }

  async #stageAndCommitDirectory(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    call: DirectoryLoadCall,
    tryReserveGate: () => boolean,
    ensureGate: () => Promise<void>,
    ensureStaging: () => CatalogDirectoryStaging,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    const validator = new DirectoryPageChainValidator({
      syntheticRootId: this.#fetcher.state.descriptor.syntheticRootId,
      checkPageUniqueness: false,
    })
    let terminalPage: CatalogPage | undefined
    const acceptPage = (page: CatalogPage): void => {
      signal.throwIfAborted()
      this.#fetcher.state.acceptValidatedPage(validator, page)
      this.#fetcher.state.stageAuthenticatedPage(ensureStaging(), page, signal)
      terminalPage = page
    }
    const commitIfComplete = (expectedPageCount: number): CommittedDirectory => {
      if (terminalPage === undefined || !terminalPage.terminal) {
        throw new CatalogProtocolViolation(
          new CatalogProtocolError('Catalog directory has no terminal page within its limit'),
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
      this.#fetcher.state.commitDirectory(ensureStaging(), committed)
      return committed
    }

    const first = await this.#fetcher.fetchPrimaryFirstPage(
      directoryId,
      directoryIdText,
      {
        signal,
        beforeDispatch: () => {
          this.#fetcher.state.checkCachedFailure(directoryIdText, call.explicitRetryWaiters > 0)
          if (tryReserveGate()) {
            ensureStaging()
          }
        },
      },
    )
    let firstPage: CatalogPage
    let deferredFirstPage = false
    try {
      signal.throwIfAborted()
      if (first.object.kind === 'failure') {
        this.#fetcher.state.recordDirectoryFailure(directoryIdText, first.object.failure)
        throw new DirectoryFailureError(first.object.failure)
      }
      firstPage = first.object.page
      if (firstPage.pageCount === 1 || tryReserveGate()) {
        acceptPage(firstPage)
        // Clear any superseded retryable failure only after an authenticated page 0
        // passes validation and staging, matching browsePage's post-validation semantics.
        this.#fetcher.state.clearSupersededFailure(directoryIdText)
        if (firstPage.pageCount === 1) {
          return commitIfComplete(1)
        }
      } else {
        deferredFirstPage = true
      }
    } finally {
      first.finish()
    }

    if (deferredFirstPage) {
      // Wait for a staging gate slot only after releasing page 0's wire slot so
      // in-progress directory loads can finish without deadlock.
      await ensureGate()
      this.#fetcher.state.requireOpen()
      signal.throwIfAborted()
      const committedWhileWaiting = this.#fetcher.state.store.loadDirectory(directoryIdText)
      if (committedWhileWaiting !== undefined) return committedWhileWaiting
      acceptPage(firstPage)
      this.#fetcher.state.clearSupersededFailure(directoryIdText)
    }

    const expectedPageCount = firstPage.pageCount
    let nextPageIndex = 1
    while (nextPageIndex < expectedPageCount) {
      const cached = this.#fetcher.state.peekUncommittedPage(directoryIdText, nextPageIndex)
      if (cached === undefined) break
      acceptPage(cached)
      nextPageIndex += 1
    }
    let committed: CommittedDirectory | undefined
    if (nextPageIndex < expectedPageCount) {
      const generation = firstPage.generation.slice()
      await runBoundedPagePipeline({
        pageCount: expectedPageCount,
        startPageIndex: nextPageIndex,
        windowSize: this.#fetcher.pipelineWindowSize,
        subscribeWake: (listener) => this.#fetcher.subscribePipelineWake(listener),
        signal,
        startPage: (pageIndex, mode, workerSignal) =>
          this.#fetcher.startPipelinePage(
            directoryId,
            directoryIdText,
            generation,
            pageIndex,
            mode,
            workerSignal,
          ),
        consumePage: (pageIndex, opened) => {
          signal.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(
              new CatalogProtocolError('Unexpected directory failure on continuation page'),
            )
          }
          acceptPage(opened.page)
          // Commit synchronously before the final page releases its wire slot
          // so any queued waiter waking up sees the committed directory immediately.
          if (pageIndex === expectedPageCount - 1) {
            committed = commitIfComplete(expectedPageCount)
          }
        },
      })
    }
    return committed ?? commitIfComplete(expectedPageCount)
  }

  #cleanupFailedLoad(staging: CatalogDirectoryStaging | undefined): void {
    staging?.abort()
  }
}
