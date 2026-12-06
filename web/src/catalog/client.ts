import type { CatalogBrowseCacheLimits } from './browse-cache'
import {
  CatalogBrowseCoordinator,
  type CatalogBrowseSession,
} from './browse-cursor'
import {
  awaitWithAbort,
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgressListener,
} from './errors'
import {
  CatalogPageFetcher,
  identityText,
  requireNonNegativePageIndex,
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
  CatalogObject,
  CatalogPage,
  ShareDescriptor,
} from './records'

export { type CatalogBrowseSession } from './browse-cursor'
export {
  CatalogClientError,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
export { MAXIMUM_CONCURRENT_DIRECTORY_LOADS } from './page-fetcher'
export { MAXIMUM_CATALOG_SPOOL_BYTES, MAXIMUM_DIRECTORY_PAGES } from './page-validator'

export type CatalogScanAction = 'continue' | 'stop'
export type CatalogScanPageVisitor = (page: CatalogPage) => CatalogScanAction

export interface CatalogScanOptions {
  readonly signal?: AbortSignal
  readonly firstPage?: CatalogPage
}

export interface CatalogClientOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store?: CatalogPageStore
  readonly now?: () => number
  /**
   * Bounds concurrent primary directory operations (`loadDirectory`,
   * `browsePage`, and `scanDirectory`, queuing fairly when full) and sets the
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

interface ScanState {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly onPage: CatalogScanPageVisitor
  readonly startEpoch: number
  readonly validator: DirectoryPageChainValidator
  readonly signal: AbortSignal
  firstPage: CatalogPage | undefined
  nextPageIndex: number
}

const STOP_SCAN_REASON = new DOMException('Catalog directory scan stopped', 'AbortError')
const NEVER_ABORTED_SIGNAL = new AbortController().signal

/**
 * Coordinates three catalog views over one unified `CatalogPageFetcher`
 * (shared per-(dir, page) in-flight deduplication and two-tier page cache):
 * - `loadDirectory` / `page` / `pages` / `entries`: full-directory verification
 *   and atomic commit into pinned transfer storage (`CatalogPageStore`), reusing
 *   all cached uncommitted pages (including non-contiguous pages) and in-flight RPCs.
 * - `browsePage` / `createBrowseSession`: on-demand forward cursor reads backed
 *   by the bounded 16 MiB browse LRU and session-scoped next-page prefetch.
 * - `scanDirectory`: non-polluting pipelined streaming reads for selection probing.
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
    }
    call.waiters += 1
    try {
      return await awaitWithAbort(call.promise, options.signal)
    } finally {
      this.#releaseDirectoryLoadWaiter(directoryIdText, call)
    }
  }

  browsePage(
    directoryId: Uint8Array,
    pageIndex: number,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogPage> {
    this.#fetcher.state.requireOpen()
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
   * Synchronously peeks a verified in-memory page across committed transfer
   * storage and the browse LRU without I/O or LRU mutation.
   */
  peekCachedPage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined {
    if (this.#fetcher.state.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#fetcher.state.peekPage(directoryIdText, pageIndex)
  }

  /**
   * Synchronously returns all verified in-memory pages currently cached for a
   * directory across committed transfer storage and the browse LRU, in ascending
   * pageIndex order without I/O or LRU mutation.
   */
  peekCachedPages(directoryId: Uint8Array): readonly CatalogPage[] {
    if (this.#fetcher.state.closed) return Object.freeze([])
    const directoryIdText = identityText(directoryId, 'directory ID')
    return this.#fetcher.state.peekPages(directoryIdText)
  }

  /**
   * Streams authenticated pages for a directory in ascending pageIndex order
   * using bounded pipelining and shared in-flight deduplication without writing
   * scanned pages into the browse LRU.
   */
  async scanDirectory(
    directoryId: Uint8Array,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const signal = options.signal ?? NEVER_ABORTED_SIGNAL
    if (this.#scanCommitted(directoryIdText, 0, onPage, signal)) return
    this.#fetcher.state.checkCachedFailure(directoryIdText, false)

    const scan: ScanState = {
      directoryId: directoryId.slice(),
      directoryIdText,
      onPage,
      startEpoch: this.#fetcher.state.directoryEpoch(directoryIdText),
      validator: new DirectoryPageChainValidator({
        syntheticRootId: this.#fetcher.state.descriptor.syntheticRootId,
        checkPageUniqueness: true,
      }),
      signal,
      firstPage: undefined,
      nextPageIndex: 0,
    }
    const suppliedFirstPage =
      options.firstPage !== undefined &&
      options.firstPage.directoryIdText === directoryIdText &&
      options.firstPage.pageIndex === 0
        ? options.firstPage
        : undefined
    const initialDone = await this.#runScanGuarded(scan, async () =>
      this.#deliverLocalScanPrefix(scan, suppliedFirstPage),
    )
    if (initialDone) return

    const releaseBudget = await this.#fetcher.acquirePrimaryBudget('interactive', signal)
    try {
      await this.#runScanGuarded(scan, () => this.#scanRemoteRemainder(scan))
    } finally {
      releaseBudget()
    }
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
      waiters: 0,
    }
    const promise = this.#loadRemote(
      directoryId,
      directoryIdText,
      explicitRetry,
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

  #releaseDirectoryLoadWaiter(directoryIdText: string, call: DirectoryLoadCall): void {
    call.waiters -= 1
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
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    const releaseBudget = await this.#fetcher.acquirePrimaryBudget('load', signal)
    try {
      this.#fetcher.state.requireOpen()
      signal.throwIfAborted()
      const committed = this.#fetcher.state.store.loadDirectory(directoryIdText)
      if (committed !== undefined) return committed
      this.#fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)
      const staging = this.#fetcher.state.store.begin(directoryIdText)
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
            this.#fetcher.state.invalidateDirectory(directoryIdText)
            return await this.#fetcher.failProtocol(error.reason)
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
      syntheticRootId: this.#fetcher.state.descriptor.syntheticRootId,
      checkPageUniqueness: false,
    })
    let terminalPage: CatalogPage | undefined
    const acceptPage = (page: CatalogPage): void => {
      signal.throwIfAborted()
      this.#fetcher.state.acceptValidatedPage(validator, page)
      this.#fetcher.state.stageAuthenticatedPage(staging, page, signal)
      terminalPage = page
    }

    const firstPage = await this.#obtainFirstPageForLoad(
      directoryId,
      directoryIdText,
      explicitRetry,
      signal,
    )
    acceptPage(firstPage)
    // Clear any superseded retryable failure only after an authenticated page 0
    // passes validation and staging, matching browsePage's post-validation semantics.
    this.#fetcher.state.clearSupersededFailure(directoryIdText)

    const expectedPageCount = firstPage.pageCount
    let nextPageIndex = 1
    if (!explicitRetry) {
      while (nextPageIndex < expectedPageCount) {
        const cached = this.#fetcher.state.peekUncommittedPage(directoryIdText, nextPageIndex)
        if (cached === undefined) break
        acceptPage(cached)
        nextPageIndex += 1
      }
    }
    if (nextPageIndex < expectedPageCount) {
      const generation = firstPage.generation.slice()
      await runBoundedPagePipeline({
        pageCount: expectedPageCount,
        startPageIndex: nextPageIndex,
        slots: this.#fetcher.pageSlots,
        signal,
        fetchPage: (pageIndex, workerSignal) =>
          this.#fetchOrReuseContinuationPage(
            directoryId,
            directoryIdText,
            generation,
            pageIndex,
            !explicitRetry,
            workerSignal,
          ),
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
    this.#fetcher.state.commitDirectory(staging, committed)
    return committed
  }

  async #obtainFirstPageForLoad(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    if (!explicitRetry) {
      const cached = this.#fetcher.state.peekUncommittedPage(directoryIdText, 0)
      if (cached !== undefined) return cached
    }
    const releaseFirstSlot = this.#fetcher.pageSlots.acquirePrimary()
    let first: CatalogObject
    try {
      first = await this.#fetcher.fetchHeldPage(
        directoryIdText,
        { directoryId, pageIndex: 0 },
        { signal, joinInflight: !explicitRetry },
      )
    } finally {
      releaseFirstSlot()
    }
    signal.throwIfAborted()
    if (first.kind === 'failure') {
      throw new DirectoryFailureError(first.failure)
    }
    return first.page
  }

  #fetchOrReuseContinuationPage(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    generation: Uint8Array<ArrayBuffer>,
    pageIndex: number,
    reuseLocalAndInflight: boolean,
    workerSignal: AbortSignal,
  ): Promise<CatalogObject> {
    if (reuseLocalAndInflight) {
      const cached = this.#fetcher.state.peekUncommittedPage(directoryIdText, pageIndex)
      if (cached !== undefined) {
        return Promise.resolve({ kind: 'page', page: cached })
      }
    }
    return this.#fetcher.fetchHeldPage(
      directoryIdText,
      { directoryId, generation, pageIndex },
      { signal: workerSignal, joinInflight: reuseLocalAndInflight },
    )
  }

  #cleanupFailedLoad(
    staging: CatalogDirectoryStaging,
    directoryIdText: string,
    error: unknown,
  ): void {
    staging.abort()
    if (error instanceof DirectoryFailureError) {
      this.#fetcher.state.recordDirectoryFailure(directoryIdText, error.failure)
    }
  }

  #scanCommitted(
    directoryIdText: string,
    startPageIndex: number,
    onPage: CatalogScanPageVisitor,
    signal: AbortSignal,
  ): boolean {
    const committed = this.#fetcher.state.store.loadDirectory(directoryIdText)
    if (committed === undefined) return false
    for (let pageIndex = startPageIndex; pageIndex < committed.pageCount; pageIndex += 1) {
      signal.throwIfAborted()
      const page = this.#fetcher.state.loadCommittedPage(committed, pageIndex, signal)
      if (onPage(page) === 'stop') return true
    }
    return true
  }

  #deliverLocalScanPrefix(scan: ScanState, suppliedFirstPage: CatalogPage | undefined): boolean {
    const localFirst = suppliedFirstPage ?? this.#fetcher.state.peekUncommittedPage(scan.directoryIdText, 0)
    if (localFirst === undefined) return false
    scan.firstPage = localFirst
    if (this.#deliverScanPage(scan, localFirst)) return true
    scan.nextPageIndex = 1
    if (this.#replayCachedScanTail(scan)) return true
    return scan.nextPageIndex >= localFirst.pageCount
  }

  #replayCachedScanTail(scan: ScanState): boolean {
    const first = scan.firstPage!
    while (scan.nextPageIndex < first.pageCount) {
      const cached = this.#fetcher.state.peekUncommittedPage(scan.directoryIdText, scan.nextPageIndex)
      if (cached === undefined) return false
      if (this.#deliverScanPage(scan, cached)) return true
      scan.nextPageIndex += 1
    }
    return false
  }

  async #scanRemoteRemainder(scan: ScanState): Promise<void> {
    this.#fetcher.state.requireOpen()
    scan.signal.throwIfAborted()
    if (this.#deliverScanIfCommitted(scan)) return
    this.#fetcher.state.checkCachedFailure(scan.directoryIdText, false)

    if (scan.firstPage === undefined) {
      const firstPage = await this.#obtainFirstPageForLoad(
        scan.directoryId,
        scan.directoryIdText,
        false,
        scan.signal,
      )
      scan.firstPage = firstPage
      const stopped = this.#deliverScanPage(scan, firstPage)
      if (this.#isScanFresh(scan)) {
        this.#fetcher.state.clearSupersededFailure(scan.directoryIdText)
      }
      if (stopped) return
      scan.nextPageIndex = 1
      if (this.#replayCachedScanTail(scan)) return
    }
    if (scan.nextPageIndex >= scan.firstPage.pageCount) return
    await this.#pipelineRemainingScanPages(scan)
  }

  #deliverScanIfCommitted(scan: ScanState): boolean {
    const committed = this.#fetcher.state.store.loadDirectory(scan.directoryIdText)
    if (committed === undefined) return false
    if (scan.firstPage !== undefined && committed.generationText !== scan.firstPage.generationText) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory switched generation within the same share instance'),
      )
    }
    const startPageIndex = scan.firstPage !== undefined ? scan.nextPageIndex : 0
    return this.#scanCommitted(scan.directoryIdText, startPageIndex, scan.onPage, scan.signal)
  }

  async #pipelineRemainingScanPages(scan: ScanState): Promise<void> {
    const firstPage = scan.firstPage!
    const generation = firstPage.generation.slice()
    const pipelineAbort = new AbortController()
    const onAbort = () => {
      if (!pipelineAbort.signal.aborted) {
        pipelineAbort.abort(scan.signal.reason ?? STOP_SCAN_REASON)
      }
    }
    scan.signal.addEventListener('abort', onAbort, { once: true })
    if (scan.signal.aborted) onAbort()
    let stopped = false
    try {
      await runBoundedPagePipeline({
        pageCount: firstPage.pageCount,
        startPageIndex: scan.nextPageIndex,
        slots: this.#fetcher.pageSlots,
        signal: pipelineAbort.signal,
        fetchPage: (pageIndex, workerSignal) =>
          this.#fetchOrReuseContinuationPage(
            scan.directoryId,
            scan.directoryIdText,
            generation,
            pageIndex,
            true,
            workerSignal,
          ),
        consumePage: async (_pageIndex, opened) => {
          if (stopped) return
          scan.signal.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(
              new CatalogClientError('Unexpected directory failure on continuation page'),
            )
          }
          if (this.#deliverScanPage(scan, opened.page)) {
            stopped = true
            if (!pipelineAbort.signal.aborted) pipelineAbort.abort(STOP_SCAN_REASON)
          }
        },
      })
    } catch (error) {
      if (stopped && !scan.signal.aborted) return
      throw error
    } finally {
      scan.signal.removeEventListener('abort', onAbort)
    }
  }

  #deliverScanPage(scan: ScanState, page: CatalogPage): boolean {
    scan.signal.throwIfAborted()
    this.#fetcher.state.acceptValidatedPage(scan.validator, page)
    return scan.onPage(page) === 'stop'
  }

  #isScanFresh(scan: ScanState): boolean {
    return !this.#fetcher.state.closed && this.#fetcher.state.directoryEpoch(scan.directoryIdText) === scan.startEpoch
  }

  async #runScanGuarded<T>(scan: ScanState, operation: () => Promise<T>): Promise<T> {
    try {
      return await operation()
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
        this.#fetcher.state.invalidateDirectory(scan.directoryIdText)
        return await this.#fetcher.failProtocol(error.reason)
      }
      if (error instanceof DirectoryFailureError && this.#isScanFresh(scan)) {
        this.#fetcher.state.recordDirectoryFailure(scan.directoryIdText, error.failure)
      }
      throw error
    }
  }
}
