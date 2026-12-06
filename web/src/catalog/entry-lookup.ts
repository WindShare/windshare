import {
  CatalogClientError,
  CatalogProtocolViolation,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import type { CatalogPageFetcher } from './page-fetcher'
import { runBoundedPagePipeline } from './page-pipeline'
import type { CommittedDirectory } from './page-store'
import { compareUtf8Bytes, DirectoryPageChainValidator } from './page-validator'
import type { CatalogEntry, CatalogPage } from './records'

export type CatalogScanAction = 'continue' | 'stop'
export type CatalogScanPageVisitor = (page: CatalogPage) => CatalogScanAction

export interface CatalogEntryMatch {
  readonly entry: CatalogEntry
  readonly page: CatalogPage
}

export type CachedEntryLookup =
  | { readonly kind: 'found'; readonly match: CatalogEntryMatch }
  | { readonly kind: 'absent' }
  | { readonly kind: 'uncertain' }

type InternalScanVisitor = (
  page: CatalogPage,
  freshValidator: DirectoryPageChainValidator | undefined,
) => CatalogScanAction

interface InternalScanOptions extends CatalogRequestOptions {
  readonly unordered: boolean
}

interface ScanState {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly onPage: InternalScanVisitor
  readonly unordered: boolean
  readonly explicitRetry: boolean
  startEpoch: number
  readonly validator: DirectoryPageChainValidator
  readonly signal: AbortSignal
  readonly deliveredPages: Set<number>
  cachedGeneration: string | undefined
  firstPage: CatalogPage | undefined
  nextPageIndex: number
}

const STOP_SCAN_REASON = new DOMException('Catalog directory scan stopped', 'AbortError')
const NEVER_ABORTED_SIGNAL = new AbortController().signal

/**
 * Binary-searches a single authenticated catalog page whose entries are
 * strictly ordered by canonical UTF-8 bytes.
 */
export function findEntryInSortedPage(
  page: CatalogPage,
  name: string,
): CatalogEntry | undefined {
  let low = 0
  let high = page.entries.length - 1
  while (low <= high) {
    const mid = (low + high) >>> 1
    const candidate = page.entries[mid]!
    const order = compareUtf8Bytes(candidate.name, name)
    if (order === 0) return candidate
    if (order < 0) low = mid + 1
    else high = mid - 1
  }
  return undefined
}

/**
 * Returns true once an authenticated page's last entry strictly exceeds `name`
 * in canonical UTF-8 order, meaning no later page in the same generation can
 * contain `name`.
 */
export function pagePassedEntryName(page: CatalogPage, name: string): boolean {
  const last = page.entries.at(-1)
  return last !== undefined && compareUtf8Bytes(last.name, name) > 0
}

type PageRangeCheck =
  | { readonly kind: 'before' }
  | { readonly kind: 'after' }
  | { readonly kind: 'empty' }
  | { readonly kind: 'found'; readonly entry: CatalogEntry }
  | { readonly kind: 'missing-in-range' }

function classifyPageRange(page: CatalogPage, name: string): PageRangeCheck {
  const first = page.entries[0]
  const last = page.entries.at(-1)
  if (first === undefined || last === undefined) return { kind: 'empty' }
  const firstOrder = compareUtf8Bytes(first.name, name)
  if (firstOrder === 0) return { kind: 'found', entry: first }
  if (firstOrder > 0) return { kind: 'before' }
  const lastOrder = compareUtf8Bytes(last.name, name)
  if (lastOrder === 0) return { kind: 'found', entry: last }
  if (lastOrder < 0) return { kind: 'after' }
  const entry = findEntryInSortedPage(page, name)
  return entry === undefined ? { kind: 'missing-in-range' } : { kind: 'found', entry }
}

/**
 * Binary-searches a fully committed directory without scanning every page.
 */
export function findCommittedEntry(
  directory: CommittedDirectory,
  name: string,
  loadPage: (pageIndex: number) => CatalogPage,
): CatalogEntryMatch | undefined {
  let low = 0
  let high = directory.pageCount - 1
  while (low <= high) {
    const mid = (low + high) >>> 1
    const page = loadPage(mid)
    const range = classifyPageRange(page, name)
    if (range.kind === 'found') return Object.freeze({ entry: range.entry, page })
    if (range.kind === 'before') {
      high = mid - 1
    } else if (range.kind === 'after') {
      low = mid + 1
    } else {
      return undefined
    }
  }
  return undefined
}

function evaluateCachedPage(
  page: CatalogPage,
  previousPage: CatalogPage | undefined,
  name: string,
): CachedEntryLookup | undefined {
  const range = classifyPageRange(page, name)
  switch (range.kind) {
    case 'found':
      return { kind: 'found', match: Object.freeze({ entry: range.entry, page }) }
    case 'missing-in-range':
      return { kind: 'absent' }
    case 'empty':
      return page.pageIndex === 0 && page.terminal ? { kind: 'absent' } : { kind: 'uncertain' }
    case 'before':
      return page.pageIndex === 0 || previousPage?.pageIndex === page.pageIndex - 1
        ? { kind: 'absent' }
        : { kind: 'uncertain' }
    case 'after':
      return page.terminal ? { kind: 'absent' } : undefined
  }
}

/**
 * Checks a sparse ascending slice of cached single-generation pages in 0 RTT.
 * Distinguishes definite absence (straddled range, adjacent-page gap, before
 * page 0, empty root page, or past terminal page) from uncached gaps that
 * still require a remote scan.
 */
export function lookupCachedEntry(
  pages: readonly CatalogPage[],
  name: string,
): CachedEntryLookup {
  let previousPage: CatalogPage | undefined
  for (const page of pages) {
    const decision = evaluateCachedPage(page, previousPage, name)
    if (decision !== undefined) return decision
    previousPage = page
  }
  return { kind: 'uncertain' }
}

/**
 * Streams authenticated directory pages in strictly ascending `pageIndex` order
 * (`0 .. pageCount - 1`) over the unified `CatalogPageFetcher` without
 * populating the browse LRU.
 */
export async function streamDirectoryPages(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  onPage: CatalogScanPageVisitor,
  options: CatalogRequestOptions = {},
): Promise<void> {
  await runDirectoryScan(fetcher, directoryId, directoryIdText, (page) => onPage(page), {
    ...options,
    unordered: false,
  })
}

/**
 * Streams authenticated directory pages without ordering guarantees, delivering
 * already-verified cached pages (including sparse pages retained in the browse
 * LRU) first in 0 RTT before fetching any remaining uncached pages. Each page
 * index is delivered at most once.
 */
export async function streamDirectoryPagesUnordered(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  onPage: CatalogScanPageVisitor,
  options: CatalogRequestOptions = {},
): Promise<void> {
  await runDirectoryScan(fetcher, directoryId, directoryIdText, (page) => onPage(page), {
    ...options,
    unordered: true,
  })
}

/**
 * Locates a single entry by canonical UTF-8 name within a directory under the
 * suite-02 single-generation invariant. Resolves in 0 RTT from committed
 * storage or cached browse pages when determinable; otherwise streams pages
 * through the unified bounded pipeline with sorted short-circuiting and
 * publishes only the matched page (+ parked forward cursor) into the browse
 * cache so immediate navigation and selection probing stay 0 RTT.
 */
export async function findDirectoryEntry(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  name: string,
  options: CatalogRequestOptions = {},
): Promise<CatalogEntryMatch | undefined> {
  const signal = options.signal ?? NEVER_ABORTED_SIGNAL
  const committed = fetcher.state.store.loadDirectory(directoryIdText)
  if (committed !== undefined) {
    return findCommittedEntry(committed, name, (pageIndex) =>
      fetcher.state.loadCommittedPage(committed, pageIndex, signal),
    )
  }

  const cachedLookup = lookupCachedEntry(
    fetcher.state.browseCache.cachedPages(directoryIdText),
    name,
  )
  if (cachedLookup.kind === 'found') {
    // Refresh LRU recency so immediate UI navigation to this page hits 0 RTT.
    fetcher.state.browseCache.getPage(directoryIdText, cachedLookup.match.page.pageIndex)
    return cachedLookup.match
  }
  if (cachedLookup.kind === 'absent') {
    return undefined
  }

  let matched: CatalogEntryMatch | undefined
  await runDirectoryScan(
    fetcher,
    directoryId,
    directoryIdText,
    (page, freshValidator) => {
      const entry = findEntryInSortedPage(page, name)
      if (entry !== undefined) {
        matched = Object.freeze({ entry, page })
        if (freshValidator !== undefined) {
          fetcher.state.publishVerifiedBrowsePage(directoryIdText, page, freshValidator)
        }
        return 'stop'
      }
      return pagePassedEntryName(page, name) ? 'stop' : 'continue'
    },
    {
      signal,
      ...(options.explicitRetry ? { explicitRetry: true } : {}),
      unordered: false,
    },
  )
  return matched
}

async function runDirectoryScan(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  onPage: InternalScanVisitor,
  options: InternalScanOptions,
): Promise<void> {
  const signal = options.signal ?? NEVER_ABORTED_SIGNAL
  const explicitRetry = options.explicitRetry ?? false
  if (scanCommitted(fetcher, directoryIdText, 0, onPage, signal)) return
  fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

  const scan: ScanState = {
    directoryId,
    directoryIdText,
    onPage,
    unordered: options.unordered,
    explicitRetry,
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
  const initialDone = await runScanGuarded(fetcher, scan, async () =>
    deliverLocalScanPrefix(fetcher, scan),
  )
  if (initialDone) return

  await runScanGuarded(fetcher, scan, () => scanRemoteRemainder(fetcher, scan))
}

function scanCommitted(
  fetcher: CatalogPageFetcher,
  directoryIdText: string,
  startPageIndex: number,
  onPage: InternalScanVisitor,
  signal: AbortSignal,
  deliveredPages?: ReadonlySet<number>,
): boolean {
  const committed = fetcher.state.store.loadDirectory(directoryIdText)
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
  const localFirst = fetcher.state.peekUncommittedPage(scan.directoryIdText, 0)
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
  const cached = fetcher.state.browseCache.cachedPages(scan.directoryIdText)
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
    const cached = fetcher.state.peekUncommittedPage(scan.directoryIdText, scan.nextPageIndex)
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
      allowCommittedCache: true,
      beforeDispatch: () => {
        // Refresh epoch at wire-slot admission so a failure or invalidation
        // that settled while queued does not suppress failure clearing.
        scan.startEpoch = fetcher.state.directoryEpoch(scan.directoryIdText)
        fetcher.state.checkCachedFailure(scan.directoryIdText, scan.explicitRetry)
      },
    },
  )
  let stopped: boolean
  try {
    scan.signal.throwIfAborted()
    if (first.object.kind === 'failure') {
      if (isScanFresh(fetcher, scan)) {
        fetcher.state.recordDirectoryFailure(scan.directoryIdText, first.object.failure)
      }
      throw new DirectoryFailureError(first.object.failure)
    }
    const firstPage = first.object.page
    scan.firstPage = firstPage
    stopped = deliverScanPage(fetcher, scan, firstPage)
    publishFreshScanFirstPage(fetcher, scan, firstPage)
  } finally {
    first.finish()
  }
  if (stopped) return true
  scan.nextPageIndex = 1
  return deliverScanIfCommitted(fetcher, scan) || replayCachedScanTail(fetcher, scan)
}

function publishFreshScanFirstPage(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
  firstPage: CatalogPage,
): void {
  if (!isScanFresh(fetcher, scan)) return
  fetcher.state.clearSupersededFailure(scan.directoryIdText)
  // A single-page synthetic root is the entry anchor for every probe (most
  // commonly a single-folder wrapper). Refilling that single tiny page once
  // after deep-browse eviction keeps repeated checkbox toggles in subfolders
  // at 0 RTT without letting multi-page scans pollute the browse LRU.
  if (
    scan.unordered &&
    scan.directoryIdText === fetcher.state.descriptor.syntheticRootId &&
    firstPage.pageCount === 1
  ) {
    fetcher.state.publishVerifiedBrowsePage(scan.directoryIdText, firstPage, scan.validator)
  }
}

function deliverScanIfCommitted(fetcher: CatalogPageFetcher, scan: ScanState): boolean {
  const committed = fetcher.state.store.loadDirectory(scan.directoryIdText)
  if (committed === undefined) return false
  const expectedGeneration = scan.firstPage?.generationText ?? scan.cachedGeneration
  if (expectedGeneration !== undefined && committed.generationText !== expectedGeneration) {
    throw new CatalogProtocolViolation(
      new CatalogClientError('Catalog directory switched generation within the same share instance'),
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
      windowSize: fetcher.pipelineWindowSize,
      subscribeWake: (listener) => fetcher.subscribePipelineWake(listener),
      signal: pipelineAbort.signal,
      startPage: (pageIndex, mode, workerSignal) =>
        fetcher.startPipelinePage(
          scan.directoryId,
          scan.directoryIdText,
          generation,
          pageIndex,
          mode,
          workerSignal,
        ),
      consumePage: (_pageIndex, opened) => {
        if (stopped) return
        scan.signal.throwIfAborted()
        if (opened.kind !== 'page') {
          throw new CatalogProtocolViolation(
            new CatalogClientError('Unexpected directory failure on continuation page'),
          )
        }
        if (deliverScanPage(fetcher, scan, opened.page)) {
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

function deliverScanPage(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
  page: CatalogPage,
): boolean {
  scan.signal.throwIfAborted()
  if (scan.cachedGeneration !== undefined && page.generationText !== scan.cachedGeneration) {
    throw new CatalogProtocolViolation(
      new CatalogClientError('Catalog directory switched generation within the same share instance'),
    )
  }
  fetcher.state.acceptValidatedPage(scan.validator, page)
  if (scan.deliveredPages.has(page.pageIndex)) {
    return false
  }
  scan.deliveredPages.add(page.pageIndex)
  return scan.onPage(page, isScanFresh(fetcher, scan) ? scan.validator : undefined) === 'stop'
}

function isScanFresh(fetcher: CatalogPageFetcher, scan: ScanState): boolean {
  return !fetcher.state.closed && fetcher.state.directoryEpoch(scan.directoryIdText) === scan.startEpoch
}

async function runScanGuarded<T>(
  fetcher: CatalogPageFetcher,
  scan: ScanState,
  operation: () => Promise<T>,
): Promise<T> {
  try {
    return await operation()
  } catch (error) {
    if (error instanceof CatalogProtocolViolation) {
      fetcher.state.invalidateDirectory(scan.directoryIdText)
      return await fetcher.failProtocol(error.reason)
    }
    throw error
  }
}
