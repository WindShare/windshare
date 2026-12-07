import { runDirectoryScan } from './directory-scan'
import type { CatalogRequestOptions } from './errors'
import type { CatalogPageFetcher } from './page-fetcher'
import type { CommittedDirectory } from './page-store'
import { compareUtf8Bytes } from './page-validator'
import type { CatalogEntry, CatalogPage } from './records'

export interface CatalogEntryMatch {
  readonly entry: CatalogEntry
  readonly page: CatalogPage
}

export type CachedEntryLookup =
  | { readonly kind: 'found'; readonly match: CatalogEntryMatch }
  | { readonly kind: 'absent' }
  | { readonly kind: 'uncertain' }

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
 * Locates a single entry by canonical UTF-8 name within a directory under the
 * suite-02 single-generation invariant. Resolves in 0 RTT from committed
 * storage or cached browse pages when determinable; otherwise streams pages
 * through the unified bounded pipeline with sorted short-circuiting and
 * publishes the matched page `k` (+ parked forward cursor) alongside its
 * immediate predecessor `k - 1` (when present) into the browse cache. Because
 * catalog pages form a forward-only hash chain, `k + 1` steps forward in O(1)
 * via the parked cursor while `k - 1` is the sole immediate neighbor that
 * cannot rewind in O(1); retaining at most `(k - 1, k)` keeps immediate
 * bidirectional navigation symmetric without thrashing the browse LRU.
 */
export async function findDirectoryEntry(
  fetcher: CatalogPageFetcher,
  directoryId: Uint8Array<ArrayBuffer>,
  directoryIdText: string,
  name: string,
  options: CatalogRequestOptions = {},
): Promise<CatalogEntryMatch | undefined> {
  const signal = options.signal ?? NEVER_ABORTED_SIGNAL
  const committed = fetcher.state.committedDirectory(directoryIdText)
  if (committed !== undefined) {
    return findCommittedEntry(committed, name, (pageIndex) =>
      fetcher.state.loadCommittedPage(committed, pageIndex, signal),
    )
  }

  const cachedLookup = lookupCachedEntry(
    fetcher.state.cachedBrowsePages(directoryIdText),
    name,
  )
  if (cachedLookup.kind === 'found') {
    const matchedIndex = cachedLookup.match.page.pageIndex
    if (matchedIndex > 0) {
      fetcher.state.touchBrowsePage(directoryIdText, matchedIndex - 1)
    }
    // Refresh LRU recency so immediate UI navigation to this page hits 0 RTT
    // while keeping matched page k fresher than its predecessor k - 1.
    fetcher.state.touchBrowsePage(directoryIdText, matchedIndex)
    return cachedLookup.match
  }
  if (cachedLookup.kind === 'absent') {
    return undefined
  }

  let matched: CatalogEntryMatch | undefined
  let previousPage: CatalogPage | undefined
  await runDirectoryScan(
    fetcher,
    directoryId,
    directoryIdText,
    (page, freshValidator) => {
      const entry = findEntryInSortedPage(page, name)
      if (entry !== undefined) {
        matched = Object.freeze({ entry, page })
        if (freshValidator !== undefined) {
          if (previousPage !== undefined && previousPage.pageIndex === page.pageIndex - 1) {
            // Publish k - 1 before k so the matched page stays fresher in the
            // LRU (and survives under 1-page budgets) while leaving cursor parking to k.
            fetcher.state.publishVerifiedBrowsePage(directoryIdText, previousPage)
          }
          fetcher.state.publishVerifiedBrowsePage(directoryIdText, page, { validator: freshValidator })
        }
        return 'stop'
      }
      previousPage = page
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
