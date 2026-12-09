import type { CatalogEntryMatch } from './entry-lookup'
import {
  CatalogClientError,
  CatalogProtocolError,
  DirectoryFailureError,
  type CatalogRequestOptions,
} from './errors'
import { identityText, type CatalogPageFetcher } from './page-fetcher'
import {
  CatalogPageStoreError,
  type CommittedDirectory,
} from './page-store'
import { DirectoryPageChainValidator } from './page-validator'
import { catalogNameCollisionKey } from './path-policy'
import type { CatalogEntry, CatalogPage } from './records'

export type CatalogScanAction = 'continue' | 'stop'
export type CatalogScanPageVisitor = (page: CatalogPage) => CatalogScanAction

// Bounds session-scoped discovery ownership state outside MemoryCatalogPageStore
// so cold unhinted fallback walks over pathological folder trees fail closed
// with browser-catalog-limit instead of growing tab heap unboundedly.
export const DEFAULT_MAX_DISCOVERY_CLAIMED_NODES = 65_536

export interface CatalogDiscoverySessionLimits {
  readonly maxClaimedNodes?: number
}

export interface CatalogDiscoveryPageOwnership {
  /**
   * Registers a selected file or traversed directory entry observed on an
   * unselected page so cross-page, cross-unselected-directory, and cross-store
   * identity and portable sibling-name collisions fail the protocol inside
   * `CatalogClient` without indexing unselected files.
   */
  claimEntry(entry: CatalogEntry): void
}

export interface CatalogDiscoveryEntryMatch {
  readonly entry: CatalogEntry
  readonly page: CatalogPage
  /**
   * Records this authenticated entry in the session's bounded ownership ledger
   * once the caller confirms the resolved path belongs to a selected target.
   */
  claim(signal?: AbortSignal): Promise<void>
}

export type CatalogDiscoveryScanVisitor = (
  page: CatalogPage,
  ownership: CatalogDiscoveryPageOwnership,
) => CatalogScanAction

export interface CatalogDiscoverySession {
  loadDirectory(
    directoryId: Uint8Array,
    options?: CatalogRequestOptions,
  ): Promise<CommittedDirectory>
  page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage>
  scanDirectoryUnordered(
    directoryId: Uint8Array,
    onPage: CatalogDiscoveryScanVisitor,
    options?: CatalogScanOptions,
  ): Promise<void>
  findEntry(
    directoryId: Uint8Array,
    name: string,
    options?: CatalogRequestOptions,
  ): Promise<CatalogDiscoveryEntryMatch | undefined>
  /**
   * Releases per-directory portable sibling-name state once an unselected
   * directory finishes scanning and will not resume via deferral.
   */
  completeDirectoryScan(directoryIdText: string): void
}

export type InternalScanVisitor = (
  page: CatalogPage,
  freshValidator: DirectoryPageChainValidator | undefined,
) => CatalogScanAction

export interface CatalogScanOptions extends CatalogRequestOptions {
  /**
   * When true, freshly verified pages belonging to small directories (at most
   * `SMALL_DIRECTORY_MAX_PAGES` pages) are published into the evictable browse
   * cache instead of discarded. Wider directories remain strictly non-polluting
   * so exploratory scans never thrash hot browse LRU entries.
   */
  readonly cacheSmallDirectory?: boolean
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
  readonly cacheSmallDirectory: boolean
  startEpoch: number
  readonly validator: DirectoryPageChainValidator
  readonly signal: AbortSignal
  readonly deliveredPages: Set<number>
  cachedGeneration: string | undefined
  firstPage: CatalogPage | undefined
  nextPageIndex: number
}

// Directories fitting within page 0 plus one pipelined continuation wave
// (4 pages / 1,024 entries) are small enough to finish in ~1 extra RTT and
// warm the 16 MiB browse LRU without risking cache thrashing during
// exploratory scans.
export const SMALL_DIRECTORY_MAX_PAGES = 4
const NEVER_ABORTED_SIGNAL = new AbortController().signal

/**
 * Streams authenticated directory pages without ordering guarantees, delivering
 * already-verified cached pages (including sparse pages retained in the browse
 * LRU) first in 0 RTT before fetching any remaining uncached pages. Non-polluting
 * by default unless `options.cacheSmallDirectory` opts small directories into
 * bounded browse-cache retention. Each page index is delivered at most once.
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
  const cacheSmallDirectory = options.cacheSmallDirectory ?? false
  await fetcher.runProtocolGuarded(async () => {
    fetcher.state.requireOpen()
    if (scanCommitted(fetcher, directoryIdText, 0, onPage, signal)) return
    fetcher.state.checkCachedFailure(directoryIdText, explicitRetry)

    const scan: ScanState = {
      directoryId,
      directoryIdText,
      onPage,
      unordered: options.unordered,
      explicitRetry,
      cacheSmallDirectory,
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
    if (deliverLocalScanPrefix(fetcher, scan)) return
    await scanRemoteRemainder(fetcher, scan)
  }, options.signal)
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
    fetcher.state.requireOpen()
    scan.cachedGeneration ??= page.generationText
    scan.deliveredPages.add(page.pageIndex)
    if (scan.onPage(page, undefined) === 'stop') return true
  }
  return cached.length === cached[0]!.pageCount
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
  fetcher.state.requireOpen()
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
    throw new CatalogProtocolError(
      'Catalog directory switched generation within the same share instance',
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
  // Fail closed before chain/generation validation and visitor delivery so
  // closed or protocol-failed sessions never emit pages, trigger failProtocol
  // after close, or early-stop past a failed speculative page.
  fetcher.state.requireOpen()
  if (scan.cachedGeneration !== undefined && page.generationText !== scan.cachedGeneration) {
    throw new CatalogProtocolError(
      'Catalog directory switched generation within the same share instance',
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
    scan.cacheSmallDirectory &&
    page.pageCount <= SMALL_DIRECTORY_MAX_PAGES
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

interface ClaimedDiscoveryNode {
  readonly directoryIdText: string
  readonly pageIndex: number
}

export type LoadCommittedDirectoryFn = (
  directoryId: Uint8Array,
  options?: CatalogRequestOptions,
) => Promise<CommittedDirectory>

export type FindDirectoryEntryFn = (
  directoryId: Uint8Array,
  name: string,
  options?: CatalogRequestOptions,
) => Promise<CatalogEntryMatch | undefined>

export function validateDiscoverySessionLimits(
  limits: CatalogDiscoverySessionLimits,
): number {
  const maxClaimedNodes = limits.maxClaimedNodes ?? DEFAULT_MAX_DISCOVERY_CLAIMED_NODES
  if (!Number.isSafeInteger(maxClaimedNodes) || maxClaimedNodes <= 0) {
    throw new RangeError('Catalog discovery claimed-node limit must be a positive safe integer')
  }
  return maxClaimedNodes
}

export function createCatalogDiscoverySession(
  fetcher: CatalogPageFetcher,
  loadDirectory: LoadCommittedDirectoryFn,
  findEntry: FindDirectoryEntryFn,
  limits?: CatalogDiscoverySessionLimits,
): CatalogDiscoverySession {
  return new ScopedCatalogDiscoverySession(fetcher, loadDirectory, findEntry, limits)
}

/**
 * Enforces bounded discovery-run ownership across mixed `loadDirectory`
 * (selected directories committed in `CatalogPageStore`), `findEntry`
 * (path-hinted single-entry lookup), and early-stopping `scanDirectoryUnordered`
 * (unselected directories).
 *
 * Unselected files are never indexed into Maps/Sets so wide directories
 * exceeding `CatalogPageStore`'s budget remain downloadable; every scanned
 * entry is still checked read-only in O(1) against committed `store.nodeOwner`
 * and previously claimed nodes to catch cross-boundary aliases immediately.
 */
class ScopedCatalogDiscoverySession implements CatalogDiscoverySession {
  readonly #fetcher: CatalogPageFetcher
  readonly #loadDirectory: LoadCommittedDirectoryFn
  readonly #findEntry: FindDirectoryEntryFn
  readonly #maxClaimedNodes: number
  readonly #claimedNodes = new Map<string, ClaimedDiscoveryNode>()
  readonly #claimedSiblingNames = new Map<string, Map<string, number>>()

  constructor(
    fetcher: CatalogPageFetcher,
    loadDirectory: LoadCommittedDirectoryFn,
    findEntry: FindDirectoryEntryFn,
    limits: CatalogDiscoverySessionLimits = {},
  ) {
    this.#fetcher = fetcher
    this.#loadDirectory = loadDirectory
    this.#findEntry = findEntry
    this.#maxClaimedNodes = validateDiscoverySessionLimits(limits)
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: CatalogRequestOptions = {},
  ): Promise<CommittedDirectory> {
    const committed = await this.#loadDirectory(directoryId, options)
    if (this.#claimedNodes.size === 0) return committed
    await this.#fetcher.runProtocolGuarded(async () => {
      this.#verifyCommittedAgainstClaimed(committed, options.signal)
    }, options.signal)
    return committed
  }

  async page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    return this.#fetcher.state.loadCommittedPage(directory, pageIndex, signal)
  }

  async scanDirectoryUnordered(
    directoryId: Uint8Array,
    onPage: CatalogDiscoveryScanVisitor,
    options: CatalogScanOptions = {},
  ): Promise<void> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    await runDirectoryScan(
      this.#fetcher,
      directoryId.slice(),
      directoryIdText,
      (page) => {
        this.#verifyScannedPageOwnership(directoryIdText, page)
        let active = true
        const ownership = this.#createPageOwnership(directoryIdText, page.pageIndex, () => active)
        try {
          return onPage(page, ownership)
        } finally {
          active = false
        }
      },
      { ...options, unordered: true },
    )
  }

  async findEntry(
    directoryId: Uint8Array,
    name: string,
    options: CatalogRequestOptions = {},
  ): Promise<CatalogDiscoveryEntryMatch | undefined> {
    this.#fetcher.state.requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const match = await this.#findEntry(directoryId, name, options)
    if (match === undefined) return undefined
    await this.#fetcher.runProtocolGuarded(async () => {
      this.#fetcher.state.requireOpen()
      options.signal?.throwIfAborted()
      this.#verifyScannedPageOwnership(directoryIdText, match.page)
      this.#validateClaimableEntry(directoryIdText, match.page.pageIndex, match.entry)
    }, options.signal)
    let claimed = false
    return Object.freeze({
      entry: match.entry,
      page: match.page,
      claim: async (signal?: AbortSignal) => {
        if (claimed) return
        await this.#fetcher.runProtocolGuarded(async () => {
          this.#fetcher.state.requireOpen()
          signal?.throwIfAborted()
          this.#recordClaim(directoryIdText, match.page.pageIndex, match.entry)
          claimed = true
        }, signal)
      },
    })
  }

  completeDirectoryScan(directoryIdText: string): void {
    this.#claimedSiblingNames.delete(directoryIdText)
  }

  #verifyCommittedAgainstClaimed(
    committed: CommittedDirectory,
    signal: AbortSignal | undefined,
  ): void {
    this.#fetcher.state.requireOpen()
    signal?.throwIfAborted()
    // Walk whichever set is smaller so cross-boundary validation stays
    // strictly sub-quadratic across both wide selected dirs and deep trees.
    if (this.#claimedNodes.size <= committed.entryCount) {
      for (const [nodeIdText, claim] of this.#claimedNodes) {
        const storeOwner = this.#fetcher.state.nodeOwner(nodeIdText)
        if (storeOwner !== undefined && storeOwner !== claim.directoryIdText) {
          throw new CatalogProtocolError('Catalog node identity is already owned by another directory')
        }
      }
      return
    }
    for (let pageIndex = 0; pageIndex < committed.pageCount; pageIndex += 1) {
      const page = this.#fetcher.state.loadCommittedPage(committed, pageIndex, signal)
      for (const entry of page.entries) {
        const claim = this.#claimedNodes.get(entry.idText)
        if (claim !== undefined && claim.directoryIdText !== committed.directoryIdText) {
          throw new CatalogProtocolError('Catalog node identity is already owned by another directory')
        }
      }
    }
  }

  #verifyScannedPageOwnership(directoryIdText: string, page: CatalogPage): void {
    for (const entry of page.entries) {
      this.#assertNodeAvailable(directoryIdText, page.pageIndex, entry.idText)
    }
  }

  #assertNodeAvailable(
    directoryIdText: string,
    pageIndex: number,
    nodeIdText: string,
  ): void {
    const storeOwner = this.#fetcher.state.nodeOwner(nodeIdText)
    if (storeOwner !== undefined && storeOwner !== directoryIdText) {
      throw new CatalogProtocolError('Catalog node identity is already owned by another directory')
    }
    const claimed = this.#claimedNodes.get(nodeIdText)
    if (claimed === undefined) return
    if (claimed.directoryIdText !== directoryIdText) {
      throw new CatalogProtocolError('Catalog node identity is already owned by another directory')
    }
    if (claimed.pageIndex !== pageIndex) {
      throw new CatalogProtocolError('Catalog directory repeats a node identity')
    }
  }

  #checkClaimedSiblingName(
    directoryIdText: string,
    pageIndex: number,
    name: string,
    pageClaimedNames: ReadonlySet<string>,
  ): string {
    const nameKey = catalogNameCollisionKey(name)
    if (pageClaimedNames.has(nameKey)) {
      throw new CatalogProtocolError('Catalog directory repeats a portable sibling name')
    }
    const existingNamePage = this.#claimedSiblingNames.get(directoryIdText)?.get(nameKey)
    if (existingNamePage !== undefined && existingNamePage !== pageIndex) {
      throw new CatalogProtocolError('Catalog directory repeats a portable sibling name')
    }
    return nameKey
  }

  #recordClaimedSiblingName(
    directoryIdText: string,
    pageIndex: number,
    nameKey: string,
    pageClaimedNames?: Set<string>,
  ): void {
    pageClaimedNames?.add(nameKey)
    let siblingNames = this.#claimedSiblingNames.get(directoryIdText)
    if (siblingNames === undefined) {
      siblingNames = new Map<string, number>()
      this.#claimedSiblingNames.set(directoryIdText, siblingNames)
    }
    siblingNames.set(nameKey, pageIndex)
  }

  #validateClaimableEntry(
    directoryIdText: string,
    pageIndex: number,
    entry: CatalogEntry,
    pageClaimedNodes?: ReadonlySet<string>,
    pageClaimedNames?: ReadonlySet<string>,
  ): string {
    const syntheticRootId = this.#fetcher.state.descriptor.syntheticRootId
    if (entry.idText === syntheticRootId) {
      throw new CatalogProtocolError('Catalog entry reuses the synthetic-root identity')
    }
    if (pageClaimedNodes?.has(entry.idText) === true) {
      throw new CatalogProtocolError('Catalog directory repeats a node identity')
    }
    this.#assertNodeAvailable(directoryIdText, pageIndex, entry.idText)
    return this.#checkClaimedSiblingName(directoryIdText, pageIndex, entry.name, pageClaimedNames ?? EMPTY_NAME_SET)
  }

  #recordClaim(
    directoryIdText: string,
    pageIndex: number,
    entry: CatalogEntry,
    pageClaimedNodes?: Set<string>,
    pageClaimedNames?: Set<string>,
  ): void {
    const nameKey = this.#validateClaimableEntry(
      directoryIdText,
      pageIndex,
      entry,
      pageClaimedNodes,
      pageClaimedNames,
    )
    if (!this.#claimedNodes.has(entry.idText) && this.#claimedNodes.size >= this.#maxClaimedNodes) {
      // Fail closed as a local browser capacity ceiling rather than a remote
      // protocol violation once bounded session ownership is saturated.
      throw new CatalogPageStoreError(
        'resource-limit',
        'Catalog discovery exceeded its ownership tracking budget',
        { storeExhausted: true },
      )
    }
    pageClaimedNodes?.add(entry.idText)
    this.#claimedNodes.set(entry.idText, { directoryIdText, pageIndex })
    this.#recordClaimedSiblingName(directoryIdText, pageIndex, nameKey, pageClaimedNames)
  }

  #createPageOwnership(
    directoryIdText: string,
    pageIndex: number,
    isActive: () => boolean,
  ): CatalogDiscoveryPageOwnership {
    const pageClaimedNodes = new Set<string>()
    const pageClaimedNames = new Set<string>()
    return {
      claimEntry: (entry) => {
        if (!isActive()) {
          throw new CatalogClientError('Catalog discovery page ownership guard is no longer active')
        }
        this.#recordClaim(directoryIdText, pageIndex, entry, pageClaimedNodes, pageClaimedNames)
      },
    }
  }
}

const EMPTY_NAME_SET: ReadonlySet<string> = new Set<string>()
