import type { CatalogBrowseCacheLimits } from './browse-cache'
import {
  CatalogBrowseCoordinator,
  type CatalogBrowseSession,
} from './browse-session'
import {
  createCatalogDiscoverySession,
  streamDirectoryPagesUnordered,
  validateDiscoverySessionLimits,
  type CatalogDiscoverySession,
  type CatalogDiscoverySessionLimits,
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
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgressListener,
} from './errors'
import {
  CatalogPageFetcher,
  identityText,
} from './page-fetcher'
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
export {
  DEFAULT_MAX_DISCOVERY_CLAIMED_NODES,
  SMALL_DIRECTORY_MAX_PAGES,
  type CatalogDiscoveryEntryMatch,
  type CatalogDiscoveryPageOwnership,
  type CatalogDiscoveryScanVisitor,
  type CatalogDiscoverySession,
  type CatalogDiscoverySessionLimits,
  type CatalogScanAction,
  type CatalogScanOptions,
  type CatalogScanPageVisitor,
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
   * `createBrowseSession`, `scanDirectoryUnordered`, and `findEntry` (with
   * interactive browse prioritized fairly per page and speculative lookahead
   * capped at `limit - 1` when `limit > 2`).
   */
  readonly maximumConcurrentLoads?: number
  readonly browseCacheLimits?: CatalogBrowseCacheLimits
  readonly discoveryLimits?: CatalogDiscoverySessionLimits
}

interface DirectoryLoadCall {
  readonly controller: AbortController
  readonly promise: Promise<CommittedDirectory>
  waiters: number
  /** Active waiters carrying `explicitRetry: true`, evaluated on admission wakeup. */
  explicitRetryWaiters: number
}

/**
 * Coordinates four orthogonal catalog workflows over one unified
 * `CatalogPageFetcher` (shared per-(dir, page) in-flight deduplication and
 * encapsulated two-tier page cache):
 * - `loadDirectory` / `page` / `pages` / `entries`: full-directory verification
 *   and atomic commit into pinned transfer storage (`CatalogPageStore`), reusing
 *   all cached uncommitted pages (including non-contiguous pages) and in-flight RPCs.
 * - `createBrowseSession`: isolated interactive forward-cursor browsing backed
 *   by the bounded 16 MiB browse LRU and session-scoped next-page prefetch.
 * - `scanDirectoryUnordered`: cached-first unordered streaming for selection
 *   shape probing and unselected-directory traversal (non-polluting by default,
 *   with optional bounded browse-cache retention for small directories).
 * - `findEntry`: canonical UTF-8 single-entry lookup with 0-RTT sparse-cache
 *   inference, ordered short-circuiting, and `(k - 1, k)` retention.
 */
export class CatalogClient {
  readonly #fetcher: CatalogPageFetcher
  readonly #browse: CatalogBrowseCoordinator
  readonly #discoveryLimits: CatalogDiscoverySessionLimits | undefined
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
    if (options.discoveryLimits !== undefined) {
      validateDiscoverySessionLimits(options.discoveryLimits)
    }
    this.#discoveryLimits = options.discoveryLimits
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: CatalogRequestOptions = {},
  ): Promise<CommittedDirectory> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = this.#fetcher.state.committedDirectory(directoryIdText)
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
   * Creates a transfer-discovery session combining full committed directory
   * loads with early-stopping unselected scans under bounded cross-page,
   * cross-directory, and cross-store ownership enforcement.
   */
  createDiscoverySession(limits?: CatalogDiscoverySessionLimits): CatalogDiscoverySession {
    return createCatalogDiscoverySession(
      this.#fetcher,
      (directoryId, options) => this.loadDirectory(directoryId, options),
      (directoryId, name, options) => this.findEntry(directoryId, name, options),
      limits ?? this.#discoveryLimits,
    )
  }

  /**
   * Streams authenticated pages for order-independent consumers (such as
   * selection shape probing), delivering already-verified cached pages
   * (including sparse browse LRU pages) first in 0 RTT before fetching missing
   * pages over the network without duplicate `pageIndex` callbacks.
   * Non-polluting by default unless `options.cacheSmallDirectory` opts small
   * directories into bounded browse-cache retention.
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
    this.#fetcher.close(reason, (closeReason) => {
      const loadCalls = [...this.#inflightLoads.values()]
      this.#inflightLoads.clear()
      for (const call of loadCalls) {
        if (!call.controller.signal.aborted) {
          call.controller.abort(closeReason)
        }
      }
      return [...this.#pendingLoadCleanup]
    })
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
    let staging: CatalogDirectoryStaging | undefined
    const ensureStaging = (): CatalogDirectoryStaging => {
      staging ??= this.#fetcher.state.beginStaging(directoryIdText)
      return staging
    }
    this.#fetcher.state.requireOpen()
    signal.throwIfAborted()
    const committed = this.#fetcher.state.committedDirectory(directoryIdText)
    if (committed !== undefined) return committed
    try {
      return await this.#fetcher.runProtocolGuarded(
        () =>
          this.#stageAndCommitDirectory(
            directoryId,
            directoryIdText,
            call,
            ensureStaging,
            signal,
          ),
        signal,
      )
    } catch (error) {
      this.#cleanupFailedLoad(staging)
      throw error
    }
  }

  async #stageAndCommitDirectory(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    call: DirectoryLoadCall,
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
        throw new CatalogProtocolError('Catalog directory has no terminal page within its limit')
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
          ensureStaging()
        },
      },
    )
    signal.throwIfAborted()
    if (first.kind === 'failure') {
      throw new DirectoryFailureError(first.failure)
    }
    const committedDuringFetch = this.#fetcher.state.committedDirectory(directoryIdText)
    if (committedDuringFetch !== undefined) {
      return committedDuringFetch
    }
    const firstPage = first.page
    acceptPage(firstPage)
    if (firstPage.pageCount === 1) {
      return commitIfComplete(1)
    }

    const expectedPageCount = firstPage.pageCount
    let nextPageIndex = 1
    while (nextPageIndex < expectedPageCount) {
      const cached = this.#fetcher.state.peekPage(directoryIdText, nextPageIndex)
      if (cached === undefined) break
      acceptPage(cached)
      nextPageIndex += 1
    }
    if (nextPageIndex < expectedPageCount) {
      await this.#fetcher.pipelineContinuationPages({
        directoryId,
        directoryIdText,
        generation: firstPage.generation.slice(),
        startPageIndex: nextPageIndex,
        pageCount: expectedPageCount,
        signal,
        onPage: (page) => {
          acceptPage(page)
        },
      })
    }
    return commitIfComplete(expectedPageCount)
  }

  #cleanupFailedLoad(staging: CatalogDirectoryStaging | undefined): void {
    staging?.abort()
  }
}
