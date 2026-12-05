import type { CatalogBrowseCacheLimits } from './browse-cache'
import { CatalogBrowseCoordinator } from './browse-cursor'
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
import type { CatalogPageStore, CommittedDirectory } from './page-store'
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

export {
  CatalogClientError,
  DirectoryFailureError,
  type CatalogOperationClient,
  type CatalogRequestOptions,
  type CatalogScanProgress,
  type CatalogScanProgressListener,
} from './errors'
export { MAXIMUM_CATALOG_SPOOL_BYTES, MAXIMUM_DIRECTORY_PAGES } from './page-validator'
export { MAXIMUM_CONCURRENT_DIRECTORY_LOADS, withCatalogLoadLock } from './runtime'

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
  /** Joinable, non-aborted active full-directory loads keyed by directoryIdText. */
  readonly #inflight = new Map<string, DirectoryLoadCall>()
  /** All unsettled load promises, including detached aborted calls pending cleanup. */
  readonly #pendingCleanup = new Set<Promise<unknown>>()

  constructor(options: CatalogClientOptions) {
    this.#runtime = new CatalogClientRuntime({
      descriptor: options.descriptor,
      operations: options.operations,
      store: options.store,
      ...(options.storageIdentity === undefined ? {} : { storageIdentity: options.storageIdentity }),
      ...(options.now === undefined ? {} : { now: options.now }),
      ...(options.maximumConcurrentLoads === undefined ? {} : { maximumConcurrentLoads: options.maximumConcurrentLoads }),
    })
    this.#browse = new CatalogBrowseCoordinator(this.#runtime, options.browseCacheLimits)
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: CatalogRequestOptions = {},
  ): Promise<CommittedDirectory> {
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = await this.#runtime.store.loadDirectory(directoryIdText)
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    if (committed !== undefined) {
      this.#browse.deleteDirectory(directoryIdText)
      return committed
    }
    const explicitRetry = options.explicitRetry ?? false
    const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
    this.#runtime.requireOpen()
    options.signal?.throwIfAborted()
    if (cachedFailure !== undefined) this.#runtime.admitRetry(cachedFailure, explicitRetry)

    let call = this.#inflight.get(directoryIdText)
    if (call !== undefined && call.controller.signal.aborted) {
      call = undefined
    }
    if (call === undefined) {
      const releaseBudget = this.#runtime.claimPrimaryBudget()
      const controller = new AbortController()
      const created: DirectoryLoadCall = {
        controller,
        promise: Promise.resolve() as unknown as Promise<CommittedDirectory>,
        waiters: 0,
      }
      const promise = this.#loadExclusive(
        directoryId.slice(),
        directoryIdText,
        explicitRetry,
        controller.signal,
      ).finally(() => {
        releaseBudget()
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

  /** Synchronously checks the in-memory browse cache without I/O or LRU mutation. */
  peekCachedBrowsePage(directoryId: Uint8Array, pageIndex: number): CatalogPage | undefined {
    if (this.#runtime.closed) return undefined
    const directoryIdText = identityText(directoryId, 'directory ID')
    requireNonNegativePageIndex(pageIndex)
    return this.#browse.peekCachedPage(directoryIdText, pageIndex)
  }

  /** Returns verified pages currently held in the browse cache for this directory. */
  cachedBrowsePages(directoryId: Uint8Array): readonly CatalogPage[] {
    if (this.#runtime.closed) return Object.freeze([])
    const directoryIdText = identityText(directoryId, 'directory ID')
    return this.#browse.cachedPages(directoryIdText)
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
      yield await this.#runtime.loadCommittedPage(directory, pageIndex, signal)
    }
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    return this.#runtime.subscribeScanProgress(listener)
  }

  page(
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
    ]
    this.#runtime.finishClose(pending)
  }

  async #loadExclusive(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    return this.#runtime.withDirectoryStoreLock(directoryIdText, signal, async () => {
      this.#runtime.requireOpen()
      signal.throwIfAborted()
      // Another receiver may have committed while this tab waited for the
      // capability-scoped directory lock.
      const committed = await this.#runtime.store.loadDirectory(directoryIdText)
      signal.throwIfAborted()
      if (committed !== undefined) {
        this.#browse.deleteDirectory(directoryIdText)
        return committed
      }
      const cachedFailure = await this.#runtime.store.loadFailure(directoryIdText)
      signal.throwIfAborted()
      if (cachedFailure !== undefined) this.#runtime.admitRetry(cachedFailure, explicitRetry)
      return this.#loadRemote(directoryId, directoryIdText, explicitRetry, signal)
    })
  }

  async #loadRemote(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    await this.#runtime.store.begin(directoryIdText)
    signal.throwIfAborted()
    try {
      try {
        return await this.#stageAndCommitDirectory(directoryId, directoryIdText, explicitRetry, signal)
      } catch (error) {
        if (error instanceof CatalogProtocolViolation) {
          this.#browse.deleteDirectory(directoryIdText)
          return await this.#runtime.failProtocol(error.reason)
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
      syntheticRootId: this.#runtime.descriptor.syntheticRootId,
      checkPageUniqueness: false,
    })
    let terminalPage: CatalogPage | undefined
    const acceptPage = async (page: CatalogPage): Promise<void> => {
      signal.throwIfAborted()
      this.#acceptWithValidator(validator, page)
      await this.#runtime.stageAuthenticatedPage(page, signal)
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
    await this.#runtime.store.commit(committed)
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
      const cached = this.#runtime.cachedFailure(error.failure)
      await this.#runtime.store.storeFailure(cached).catch((persistenceError: unknown) => {
        throw new AggregateError(
          [error, persistenceError],
          'Authenticated directory failure could not be persisted',
          { cause: error },
        )
      })
      return
    }
    await this.#runtime.store.abort(directoryIdText).catch((cleanupError: unknown) => {
      throw new AggregateError([error, cleanupError], 'Catalog failure and staging cleanup failed', { cause: error })
    })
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
