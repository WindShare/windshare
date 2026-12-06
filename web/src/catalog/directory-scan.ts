import {
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
} from './errors'
import { runBoundedPagePipeline } from './page-pipeline'
import {
  CatalogPageValidationError,
  DirectoryPageChainValidator,
} from './page-validator'
import type { CatalogObject, CatalogPage } from './records'
import type { CatalogClientRuntime } from './runtime'

export type CatalogScanAction =
  | 'continue'
  | 'stop'
  | 'retain-and-continue'
  | 'retain-and-stop'

export type CatalogScanPageVisitor = (page: CatalogPage) => CatalogScanAction

export interface CatalogScanOptions {
  readonly signal?: AbortSignal
  readonly useCachedPages?: boolean
  readonly firstPage?: CatalogPage
}

interface ActiveScan {
  readonly controller: AbortController
  promise: Promise<void>
}

interface ScanExecution {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly onPage: CatalogScanPageVisitor
  readonly useCachedPages: boolean
  readonly suppliedFirstPage: CatalogPage | undefined
  readonly startEpoch: number
  readonly validator: DirectoryPageChainValidator
  readonly signal: AbortSignal
  firstPage: CatalogPage | undefined
  originSeq: number | undefined
  nextPageIndex: number
}

const STOP_SCAN_REASON = new DOMException('Catalog directory scan stopped', 'AbortError')

/**
 * Streams authenticated directory pages in ascending pageIndex order using
 * bounded pipelining without populating `CatalogBrowseCache` with non-matching
 * pages. Callers opt in per page (`retain-and-continue` / `retain-and-stop`) so
 * background ancestor scans never evict the user's active browse window.
 */
export class CatalogDirectoryScanner {
  readonly #runtime: CatalogClientRuntime
  readonly #activeScans = new Set<ActiveScan>()

  constructor(runtime: CatalogClientRuntime) {
    this.#runtime = runtime
  }

  abortAndCollectPending(reason: unknown): readonly Promise<unknown>[] {
    const pending: Promise<unknown>[] = []
    for (const scan of this.#activeScans) {
      if (!scan.controller.signal.aborted) {
        scan.controller.abort(reason)
      }
      pending.push(scan.promise)
    }
    return pending
  }

  async scanDirectory(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    const scanController = new AbortController()
    const onParentAbort = () => {
      if (!scanController.signal.aborted) {
        scanController.abort(options.signal?.reason ?? new DOMException('Operation aborted', 'AbortError'))
      }
    }
    options.signal?.addEventListener('abort', onParentAbort, { once: true })
    if (options.signal?.aborted) onParentAbort()

    const activeScan: ActiveScan = {
      controller: scanController,
      promise: Promise.resolve(),
    }
    const promise = this.#runScan(
      directoryId,
      directoryIdText,
      onPage,
      options,
      scanController.signal,
    ).finally(() => {
      options.signal?.removeEventListener('abort', onParentAbort)
      this.#activeScans.delete(activeScan)
    })
    activeScan.promise = promise
    this.#activeScans.add(activeScan)
    return await promise
  }

  async #runScan(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions,
    signal: AbortSignal,
  ): Promise<void> {
    this.#runtime.requireOpen()
    signal.throwIfAborted()
    if (this.#scanCommitted(directoryIdText, 0, onPage, signal)) return
    this.#runtime.checkCachedFailure(directoryIdText, false)

    const releaseDirectory = this.#runtime.browseCache.retainDirectory(directoryIdText)
    try {
      const scan = this.#createExecution(directoryId, directoryIdText, onPage, options, signal)
      const initialDone = await this.#runGuarded(scan, async () => this.#deliverLocalPrefix(scan))
      if (initialDone) return

      const releaseBudget = await this.#runtime.acquirePrimaryBudget('interactive', signal)
      try {
        await this.#runGuarded(scan, () => this.#scanRemoteRemainder(scan))
      } finally {
        releaseBudget()
      }
    } finally {
      releaseDirectory()
    }
  }

  #createExecution(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    onPage: CatalogScanPageVisitor,
    options: CatalogScanOptions,
    signal: AbortSignal,
  ): ScanExecution {
    const suppliedFirstPage =
      options.firstPage !== undefined &&
      options.firstPage.directoryIdText === directoryIdText &&
      options.firstPage.pageIndex === 0
        ? options.firstPage
        : undefined
    return {
      directoryId,
      directoryIdText,
      onPage,
      useCachedPages: options.useCachedPages ?? true,
      suppliedFirstPage,
      startEpoch: this.#runtime.directoryEpoch(directoryIdText),
      validator: new DirectoryPageChainValidator({
        syntheticRootId: this.#runtime.descriptor.syntheticRootId,
        checkPageUniqueness: true,
      }),
      signal,
      firstPage: undefined,
      originSeq: undefined,
      nextPageIndex: 0,
    }
  }

  #scanCommitted(
    directoryIdText: string,
    startPageIndex: number,
    onPage: CatalogScanPageVisitor,
    signal: AbortSignal,
  ): boolean {
    const committed = this.#runtime.store.loadDirectory(directoryIdText)
    if (committed === undefined) return false
    for (let pageIndex = startPageIndex; pageIndex < committed.pageCount; pageIndex += 1) {
      signal.throwIfAborted()
      const page = this.#runtime.loadCommittedPage(committed, pageIndex, signal)
      if (isStopAction(onPage(page))) return true
    }
    return true
  }

  #deliverLocalPrefix(scan: ScanExecution): boolean {
    let localFirst = scan.suppliedFirstPage
    if (localFirst !== undefined) {
      const current = this.#runtime.browseCache.generationState(scan.directoryIdText)
      if (current === undefined) {
        scan.originSeq = this.#runtime.browseCache.nextOriginSeq()
      } else if (current.generationText === localFirst.generationText) {
        scan.originSeq = current.originSeq
      }
      // If browseCache already holds a different generation, leave originSeq
      // undefined so retaining this supplied page cannot clobber the newer one.
    } else if (scan.useCachedPages) {
      const cached = this.#runtime.browseCache.peekPageWithOrigin(scan.directoryIdText, 0)
      if (cached !== undefined) {
        localFirst = cached.page
        scan.originSeq = cached.originSeq
      }
    }
    if (localFirst === undefined) return false
    scan.firstPage = localFirst
    if (this.#deliverPage(scan, localFirst)) return true
    scan.nextPageIndex = 1
    if (scan.useCachedPages && this.#replayCachedTail(scan)) return true
    return scan.nextPageIndex >= localFirst.pageCount
  }

  #replayCachedTail(scan: ScanExecution): boolean {
    const first = scan.firstPage!
    while (scan.nextPageIndex < first.pageCount) {
      const cached = this.#runtime.browseCache.peekPage(scan.directoryIdText, scan.nextPageIndex)
      if (cached === undefined || cached.generationText !== first.generationText) return false
      if (this.#deliverPage(scan, cached)) return true
      scan.nextPageIndex += 1
    }
    return false
  }

  async #scanRemoteRemainder(scan: ScanExecution): Promise<void> {
    this.#runtime.requireOpen()
    scan.signal.throwIfAborted()
    if (this.#deliverIfCommittedWhileQueued(scan)) return
    this.#runtime.checkCachedFailure(scan.directoryIdText, false)

    if (scan.firstPage === undefined) {
      scan.originSeq = this.#runtime.browseCache.nextOriginSeq()
      const firstPage = await this.#fetchFirstPage(scan.directoryId, scan.signal)
      scan.firstPage = firstPage
      const stopped = this.#deliverPage(scan, firstPage)
      if (this.#isFresh(scan)) {
        this.#runtime.clearSupersededFailure(scan.directoryIdText)
      }
      if (stopped) return
      scan.nextPageIndex = 1
      if (scan.useCachedPages && this.#replayCachedTail(scan)) return
    }
    if (scan.nextPageIndex >= scan.firstPage.pageCount) return
    await this.#pipelineRemainingPages(scan)
  }

  #deliverIfCommittedWhileQueued(scan: ScanExecution): boolean {
    const committed = this.#runtime.store.loadDirectory(scan.directoryIdText)
    if (committed === undefined) return false
    const startPageIndex =
      scan.firstPage !== undefined && committed.generationText === scan.firstPage.generationText
        ? scan.nextPageIndex
        : 0
    return this.#scanCommitted(scan.directoryIdText, startPageIndex, scan.onPage, scan.signal)
  }

  async #pipelineRemainingPages(scan: ScanExecution): Promise<void> {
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
        slots: this.#runtime.pageSlots,
        signal: pipelineAbort.signal,
        fetchPage: (pageIndex, workerSignal) =>
          this.#fetchOrPeekContinuationPage(scan, generation, pageIndex, workerSignal),
        consumePage: async (_pageIndex, opened) => {
          if (stopped) return
          scan.signal.throwIfAborted()
          if (opened.kind !== 'page') {
            throw new CatalogProtocolViolation(
              new CatalogClientError('Unexpected directory failure on continuation page'),
            )
          }
          if (this.#deliverPage(scan, opened.page)) {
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

  #fetchOrPeekContinuationPage(
    scan: ScanExecution,
    generation: Uint8Array<ArrayBuffer>,
    pageIndex: number,
    workerSignal: AbortSignal,
  ): Promise<CatalogObject> {
    if (scan.useCachedPages) {
      const cached = this.#runtime.browseCache.peekPage(scan.directoryIdText, pageIndex)
      if (cached !== undefined && cached.generationText === scan.firstPage!.generationText) {
        return Promise.resolve({ kind: 'page', page: cached })
      }
    }
    return this.#runtime.fetchAndDecodePage(
      { directoryId: scan.directoryId, generation, pageIndex },
      workerSignal,
    )
  }

  async #fetchFirstPage(
    directoryId: Uint8Array<ArrayBuffer>,
    signal: AbortSignal,
  ): Promise<CatalogPage> {
    const releaseSlot = this.#runtime.pageSlots.acquirePrimary()
    let opened: CatalogObject
    try {
      opened = await this.#runtime.fetchAndDecodePage({ directoryId, pageIndex: 0 }, signal)
    } finally {
      releaseSlot()
    }
    signal.throwIfAborted()
    if (opened.kind === 'failure') {
      throw new DirectoryFailureError(opened.failure)
    }
    return opened.page
  }

  #deliverPage(scan: ScanExecution, page: CatalogPage): boolean {
    scan.signal.throwIfAborted()
    try {
      scan.validator.accept(page)
    } catch (error) {
      if (error instanceof CatalogPageValidationError) {
        throw new CatalogProtocolViolation(new CatalogClientError(error.message, { cause: error }))
      }
      throw error
    }
    const action = scan.onPage(page)
    if (
      (action === 'retain-and-continue' || action === 'retain-and-stop') &&
      this.#isFresh(scan) &&
      scan.originSeq !== undefined
    ) {
      this.#runtime.retainVerifiedBrowsePage(scan.directoryIdText, page, scan.originSeq)
    }
    return isStopAction(action)
  }

  #isFresh(scan: ScanExecution): boolean {
    return !this.#runtime.closed && this.#runtime.directoryEpoch(scan.directoryIdText) === scan.startEpoch
  }

  async #runGuarded<T>(scan: ScanExecution, operation: () => Promise<T>): Promise<T> {
    try {
      return await operation()
    } catch (error) {
      if (error instanceof CatalogProtocolViolation) {
        this.#runtime.invalidateDirectory(scan.directoryIdText)
        return await this.#runtime.failProtocol(error.reason)
      }
      if (error instanceof DirectoryFailureError && this.#isFresh(scan)) {
        this.#runtime.recordDirectoryFailure(scan.directoryIdText, error.failure)
      }
      throw error
    }
  }
}

function isStopAction(action: CatalogScanAction): boolean {
  return action === 'stop' || action === 'retain-and-stop'
}
