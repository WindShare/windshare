import {
  CatalogProtocolError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import type { CatalogPageFetcher } from './page-fetcher'
import { DirectoryPageChainValidator } from './page-validator'
import type { CatalogPage } from './records'

export type CatalogScanAction = 'continue' | 'stop'
export type CatalogScanPageVisitor = (page: CatalogPage) => CatalogScanAction

export type InternalScanVisitor = (
  page: CatalogPage,
  freshValidator: DirectoryPageChainValidator | undefined,
) => CatalogScanAction

export interface CatalogScanOptions extends CatalogRequestOptions {
  /**
   * When set to a positive safe integer, freshly verified pages belonging to
   * directories with `pageCount <= retainBrowseCacheMaxPages` are published
   * into the evictable browse cache instead of discarded. Directories wider
   * than this ceiling remain strictly non-polluting so exploratory scans never
   * thrash hot browse LRU entries.
   */
  readonly retainBrowseCacheMaxPages?: number
}

export interface InternalScanOptions extends CatalogScanOptions {
  readonly unordered: boolean
}

interface ScanState {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly onPage: InternalScanVisitor
  readonly unordered: boolean
  readonly explicitRetry: boolean
  readonly retainBrowseCacheMaxPages: number | undefined
  startEpoch: number
  readonly validator: DirectoryPageChainValidator
  readonly signal: AbortSignal
  readonly deliveredPages: Set<number>
  cachedGeneration: string | undefined
  firstPage: CatalogPage | undefined
  nextPageIndex: number
}

const NEVER_ABORTED_SIGNAL = new AbortController().signal

/**
 * Streams authenticated directory pages without ordering guarantees, delivering
 * already-verified cached pages (including sparse pages retained in the browse
 * LRU) first in 0 RTT before fetching any remaining uncached pages. Non-polluting
 * by default unless `options.retainBrowseCacheMaxPages` explicitly opts small
 * directories into bounded browse-cache retention. Each page index is delivered
 * at most once.
 */
export async function streamDirectoryPagesUnordered(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  onPage: CatalogScanPageVisitor,
  options: CatalogScanOptions = {},
): Promise<void> {
  await runDirectoryScan(fetcher, directoryId, directoryIdText, (page) => onPage(page), {
    ...options,
    unordered: true,
  })
}

export async function runDirectoryScan(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  onPage: InternalScanVisitor,
  options: InternalScanOptions,
): Promise<void> {
  const signal = options.signal ?? NEVER_ABORTED_SIGNAL
  const explicitRetry = options.explicitRetry ?? false
  const retainBrowseCacheMaxPages = validateRetainBrowseCacheMaxPages(options.retainBrowseCacheMaxPages)
  if (scanCommitted(fetcher, directoryIdText, 0, onPage, signal)) return
  fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

  const scan: ScanState = {
    directoryId,
    directoryIdText,
    onPage,
    unordered: options.unordered,
    explicitRetry,
    retainBrowseCacheMaxPages,
    startEpoch: fetcher.state.directoryEpoch(directoryIdText),
    validator: new DirectoryPageChainValidator({
      syntheticRootId: fetcher.state.descriptor.syntheticRootId,
      checkPageUniqueness: true,
    }),
    signal,
    deliveredPages: new Set(),
    cachedGeneration: undefined,
    firstPage: undefined,
    nextPageIndex: 0,
  }
  await fetcher.runProtocolGuarded(directoryIdText, async () => {
    if (deliverLocalScanPrefix(fetcher, scan)) return
    await scanRemoteRemainder(fetcher, scan)
  })
}

function scanCommitted(
  fetcher: CatalogPageFetcher,
  directoryIdText: string,
  startPageIndex: number,
  onPage: InternalScanVisitor,
  signal: AbortSignal,
  deliveredPages?: ReadonlySet<number>,
): boolean {
  const committed = fetcher.state.committedDirectory(directoryIdText)
  if (committed === undefined) return false
  for (let pageIndex = startPageIndex; pageIndex < committed.pageCount; pageIndex += 1) {
    signal.throwIfAborted()
    if (deliveredPages?.has(pageIndex)) continue
    const page = fetcher.state.loadCommittedPage(committed, pageIndex, signal)
    if (onPage(page, undefined) === 'stop') return true
  }
  return true
}

function deliverLocalScanPrefix(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
): boolean {
  if (scan.unordered && deliverCachedPagesFirst(fetcher, scan)) {
    return true
  }
  const localFirst = fetcher.state.peekPage(scan.directoryIdText, 0)
  if (localFirst === undefined) return false
  scan.firstPage = localFirst
  if (deliverScanPage(fetcher, scan, localFirst)) return true
  scan.nextPageIndex = 1
  if (replayCachedScanTail(fetcher, scan)) return true
  return scan.nextPageIndex >= localFirst.pageCount
}

function deliverCachedPagesFirst(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
): boolean {
  const cached = fetcher.state.cachedBrowsePages(scan.directoryIdText)
  if (cached.length === 0) return false
  for (const page of cached) {
    scan.signal.throwIfAborted()
    scan.cachedGeneration ??= page.generationText
    scan.deliveredPages.add(page.pageIndex)
    if (scan.onPage(page, undefined) === 'stop') return true
  }
  return cached.length >= cached[0]!.pageCount
}

function replayCachedScanTail(fetcher: CatalogPageFetcher, scan: ScanState): boolean {
  const first = scan.firstPage!
  while (scan.nextPageIndex < first.pageCount) {
    const cached = fetcher.state.peekPage(scan.directoryIdText, scan.nextPageIndex)
    if (cached === undefined) return false
    if (deliverScanPage(fetcher, scan, cached)) return true
    scan.nextPageIndex += 1
  }
  return false
}

async function scanRemoteRemainder(fetcher: CatalogPageFetcher, scan: ScanState): Promise<void> {
  fetcher.state.requireOpen()
  scan.signal.throwIfAborted()
  if (deliverScanIfCommitted(fetcher, scan)) return
  fetcher.state.checkCachedFailure(scan.directoryIdText, scan.explicitRetry)

  if (scan.firstPage === undefined && await fetchAndDeliverScanFirstPage(fetcher, scan)) {
    return
  }
  if (scan.nextPageIndex >= scan.firstPage!.pageCount) return
  await pipelineRemainingScanPages(fetcher, scan)
}

async function fetchAndDeliverScanFirstPage(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
): Promise<boolean> {
  const first = await fetcher.fetchPrimaryFirstPage(
    scan.directoryId,
    scan.directoryIdText,
    {
      signal: scan.signal,
      beforeDispatch: () => {
        // Refresh epoch at wire-slot admission so a failure or invalidation
        // that settled while queued does not suppress failure clearing.
        scan.startEpoch = fetcher.state.directoryEpoch(scan.directoryIdText)
        fetcher.state.checkCachedFailure(scan.directoryIdText, scan.explicitRetry)
      },
    },
  )
  scan.signal.throwIfAborted()
  if (first.kind === 'failure') {
    throw new DirectoryFailureError(first.failure)
  }
  const firstPage = first.page
  scan.firstPage = firstPage
  const stopped = deliverScanPage(fetcher, scan, firstPage)
  if (stopped) return true
  scan.nextPageIndex = 1
  return deliverScanIfCommitted(fetcher, scan) || replayCachedScanTail(fetcher, scan)
}

function deliverScanIfCommitted(fetcher: CatalogPageFetcher, scan: ScanState): boolean {
  const committed = fetcher.state.committedDirectory(scan.directoryIdText)
  if (committed === undefined) return false
  const expectedGeneration = scan.firstPage?.generationText ?? scan.cachedGeneration
  if (expectedGeneration !== undefined && committed.generationText !== expectedGeneration) {
    throw new CatalogProtocolViolation(
      new CatalogProtocolError('Catalog directory switched generation within the same share instance'),
    )
  }
  const startPageIndex = scan.firstPage !== undefined ? scan.nextPageIndex : 0
  return scanCommitted(
    fetcher,
    scan.directoryIdText,
    startPageIndex,
    scan.onPage,
    scan.signal,
    scan.deliveredPages,
  )
}

async function pipelineRemainingScanPages(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
): Promise<void> {
  const firstPage = scan.firstPage!
  await fetcher.pipelineContinuationPages({
    directoryId: scan.directoryId,
    directoryIdText: scan.directoryIdText,
    generation: firstPage.generation.slice(),
    startPageIndex: scan.nextPageIndex,
    pageCount: firstPage.pageCount,
    signal: scan.signal,
    onPage: (page) => (deliverScanPage(fetcher, scan, page) ? 'stop' : 'continue'),
  })
}

function deliverScanPage(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
  page: CatalogPage,
): boolean {
  scan.signal.throwIfAborted()
  if (scan.cachedGeneration !== undefined && page.generationText !== scan.cachedGeneration) {
    throw new CatalogProtocolViolation(
      new CatalogProtocolError('Catalog directory switched generation within the same share instance'),
    )
  }
  fetcher.state.acceptValidatedPage(scan.validator, page)
  const freshValidator = fetcher.state.isDirectoryFresh(scan.directoryIdText, scan.startEpoch)
    ? scan.validator
    : undefined
  // Publish freshly verified small-directory pages before checking deliveredPages
  // so an early stop or post-eviction refetch still leaves the browse cache warm.
  if (
    freshValidator !== undefined &&
    scan.retainBrowseCacheMaxPages !== undefined &&
    page.pageCount <= scan.retainBrowseCacheMaxPages
  ) {
    fetcher.state.publishVerifiedBrowsePage(scan.directoryIdText, page, {
      validator: freshValidator,
      expectedEpoch: scan.startEpoch,
      skipIfCached: true,
    })
  }
  if (scan.deliveredPages.has(page.pageIndex)) {
    return false
  }
  scan.deliveredPages.add(page.pageIndex)
  return scan.onPage(page, freshValidator) === 'stop'
}

function validateRetainBrowseCacheMaxPages(limit: number | undefined): number | undefined {
  if (limit === undefined) return undefined
  if (!Number.isSafeInteger(limit) || limit <= 0) {
    throw new RangeError('Catalog scan browse-cache page limit must be a positive safe integer')
  }
  return limit
}
