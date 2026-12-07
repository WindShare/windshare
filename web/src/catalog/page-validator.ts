import { equalBytes } from '../crypto/bytes'
import { CatalogProtocolError } from './errors'
import { catalogNameCollisionKey } from './path-policy'
import {
  CATALOG_DIRECTORY_ENTRIES,
  type CatalogEntry,
  type CatalogPage,
} from './records'

// Byte-limited pages need not be full; every nonterminal page still owns an entry.
export const MAXIMUM_DIRECTORY_PAGES = CATALOG_DIRECTORY_ENTRIES
export const MAXIMUM_CATALOG_SPOOL_BYTES = 256 * 1024 * 1024

const ZERO_COMMITMENT = new Uint8Array(32)
const TEXT_ENCODER = new TextEncoder()

interface PageOrderBounds {
  readonly first: Uint8Array<ArrayBuffer> | undefined
  readonly last: Uint8Array<ArrayBuffer> | undefined
}

interface VerifiedPageSummary {
  readonly syntheticRootId: string
  readonly uniquenessChecked: boolean
  readonly firstEntryName: Uint8Array<ArrayBuffer> | undefined
  readonly lastEntryName: Uint8Array<ArrayBuffer> | undefined
}

// Memoizes immutable per-page intrinsic checks (synthetic-root rejection,
// intra-page UTF-8 order, and optional intra-page uniqueness) so replaying
// frozen verified pages from CatalogBrowseCache or across page-0 fetch/caller
// boundaries runs in O(1) while every validator still enforces cross-page
// commitment chaining, entry/spool budgets, and sort boundaries.
const VERIFIED_PAGE_SUMMARIES = new WeakMap<CatalogPage, VerifiedPageSummary>()

/**
 * Validates strict UTF-8 byte order for a single catalog page, optionally
 * continuing from the last entry name of the preceding page. Shared between
 * handshake root-preload admission and live LIST_CHILDREN validation.
 */
export function validateCatalogPageOrder(
  entries: readonly CatalogEntry[],
  previous?: Uint8Array<ArrayBuffer>,
): Uint8Array<ArrayBuffer> | undefined {
  return validateCatalogPageOrderBounds(entries, previous).last ?? previous
}

/**
 * Validates single-page intrinsic protocol invariants (synthetic-root non-reuse,
 * strict intra-page UTF-8 canonical order, and optional intra-page node and
 * portable sibling-name uniqueness), reusing `VERIFIED_PAGE_SUMMARIES`
 * memoization for frozen pages so downstream chain validators run in O(1).
 */
export function validateCatalogPageIntrinsic(
  page: CatalogPage,
  syntheticRootId: string,
  checkPageUniqueness = true,
): void {
  ensureVerifiedPageSummary(page, syntheticRootId, checkPageUniqueness)
}

function ensureVerifiedPageSummary(
  page: CatalogPage,
  syntheticRootId: string,
  checkPageUniqueness: boolean,
): VerifiedPageSummary {
  const cached = VERIFIED_PAGE_SUMMARIES.get(page)
  if (
    cached !== undefined &&
    cached.syntheticRootId === syntheticRootId &&
    (!checkPageUniqueness || cached.uniquenessChecked)
  ) {
    return cached
  }
  const { entries } = page
  const immutable = checkSyntheticRootAndImmutability(page, entries, syntheticRootId)
  const bounds = validateCatalogPageOrderBounds(entries)
  if (checkPageUniqueness) {
    checkPageEntriesUniqueness(entries)
  }
  const summary: VerifiedPageSummary = {
    syntheticRootId,
    uniquenessChecked: checkPageUniqueness,
    firstEntryName: bounds.first,
    lastEntryName: bounds.last,
  }
  if (immutable) {
    VERIFIED_PAGE_SUMMARIES.set(page, summary)
  }
  return summary
}

function checkSyntheticRootAndImmutability(
  page: CatalogPage,
  entries: readonly CatalogEntry[],
  syntheticRootId: string,
): boolean {
  let immutable = Object.isFrozen(page) && Object.isFrozen(entries)
  for (const entry of entries) {
    if (immutable && !Object.isFrozen(entry)) immutable = false
    if (entry.idText === syntheticRootId) {
      // Every ordinary node is claimed by one parent entry; accepting the
      // synthetic root as a child would create an unarbitratable root cycle.
      throw new CatalogProtocolError('Catalog entry reuses the synthetic-root identity')
    }
  }
  return immutable
}

function validateCatalogPageOrderBounds(
  entries: readonly CatalogEntry[],
  previous?: Uint8Array<ArrayBuffer>,
): PageOrderBounds {
  let first: Uint8Array<ArrayBuffer> | undefined
  let last = previous
  for (const entry of entries) {
    const encoded = TEXT_ENCODER.encode(entry.name)
    if (last !== undefined && compareBytes(last, encoded) >= 0) {
      throw new CatalogProtocolError('Catalog entries are not in strict canonical-name order')
    }
    first ??= encoded
    last = encoded
  }
  return { first, last: first === undefined ? undefined : last }
}

export interface DirectoryPageChainValidatorOptions {
  readonly syntheticRootId: string
  /**
   * Enforce intra-page node and portable sibling-name uniqueness using ephemeral
   * per-page sets (<= 256 entries, O(1) retained memory). Full-directory commits
   * delegate cross-page and cross-directory ownership to CatalogPageStore so
   * parked browse cursors never retain O(N) sets outside their byte budget.
   */
  readonly checkPageUniqueness?: boolean
}

/**
 * Incrementally validates a directory generation's cross-page protocol
 * invariants (chain linkage, consistent pageCount/omittedCount, strict UTF-8
 * entry order, spool/entry limits, and O(1) per-page uniqueness) in strictly
 * O(1) retained memory.
 */
export class DirectoryPageChainValidator {
  readonly #syntheticRootId: string
  readonly #checkPageUniqueness: boolean
  #generation: Uint8Array<ArrayBuffer> | undefined
  #generationText = ''
  #pageCount = 0
  #omittedCount: bigint | undefined
  #nextPageIndex = 0
  #previousCommitment: Uint8Array<ArrayBuffer> = ZERO_COMMITMENT.slice()
  #lastEntryName: Uint8Array<ArrayBuffer> | undefined
  #entryCount = 0
  #spoolBytes = 0
  #terminal = false

  constructor(options: DirectoryPageChainValidatorOptions) {
    this.#syntheticRootId = options.syntheticRootId
    this.#checkPageUniqueness = options.checkPageUniqueness ?? false
  }

  get generation(): Uint8Array<ArrayBuffer> | undefined {
    return this.#generation
  }

  get generationText(): string {
    return this.#generationText
  }

  get pageCount(): number {
    return this.#pageCount
  }

  get omittedCount(): bigint | undefined {
    return this.#omittedCount
  }

  get nextPageIndex(): number {
    return this.#nextPageIndex
  }

  get entryCount(): number {
    return this.#entryCount
  }

  get terminal(): boolean {
    return this.#terminal
  }

  /**
   * Reports whether `commitment` equals the hash of page `nextPageIndex - 1`
   * (or the all-zero genesis commitment when `nextPageIndex === 0`) without
   * exposing mutable internal buffer state.
   */
  matchesPreviousCommitment(commitment: Uint8Array): boolean {
    return equalBytes(this.#previousCommitment, commitment)
  }

  /**
   * Returns an isolated O(1) copy so concurrent or failed browse steps cannot
   * mutate a cursor parked in CatalogBrowseCache.
   */
  clone(): DirectoryPageChainValidator {
    const copy = new DirectoryPageChainValidator({
      syntheticRootId: this.#syntheticRootId,
      checkPageUniqueness: this.#checkPageUniqueness,
    })
    copy.#generation = this.#generation?.slice()
    copy.#generationText = this.#generationText
    copy.#pageCount = this.#pageCount
    copy.#omittedCount = this.#omittedCount
    copy.#nextPageIndex = this.#nextPageIndex
    copy.#previousCommitment = this.#previousCommitment.slice()
    copy.#lastEntryName = this.#lastEntryName?.slice()
    copy.#entryCount = this.#entryCount
    copy.#spoolBytes = this.#spoolBytes
    copy.#terminal = this.#terminal
    return copy
  }

  accept(page: CatalogPage): void {
    if (this.#terminal) {
      throw new CatalogProtocolError('Catalog page follows the terminal page')
    }
    this.#validateHeader(page)
    const nextSpoolBytes = this.#spoolBytes + page.encodedBytes
    if (nextSpoolBytes > MAXIMUM_CATALOG_SPOOL_BYTES) {
      throw new CatalogProtocolError('Catalog payload exceeded its spool admission')
    }
    const nextEntryCount = this.#entryCount + page.entries.length
    if (
      nextEntryCount > CATALOG_DIRECTORY_ENTRIES ||
      BigInt(nextEntryCount) + page.omittedCount > BigInt(CATALOG_DIRECTORY_ENTRIES)
    ) {
      throw new CatalogProtocolError('Catalog directory exceeds its entry limit')
    }
    const nextLastName = this.#validateEntries(page)
    this.#commitAccepted(page, nextSpoolBytes, nextEntryCount, nextLastName)
  }

  #validateHeader(page: CatalogPage): void {
    if (page.pageIndex !== this.#nextPageIndex) {
      throw new CatalogProtocolError('Catalog page chain has a gap or generation splice')
    }
    if (this.#generation === undefined) {
      if (page.pageIndex !== 0 || page.pageCount > MAXIMUM_DIRECTORY_PAGES) {
        throw new CatalogProtocolError('Catalog directory exceeds its page limit')
      }
      if (!equalBytes(page.previousCommitment, ZERO_COMMITMENT)) {
        throw new CatalogProtocolError('Catalog page chain has a gap or generation splice')
      }
      return
    }
    if (
      !equalBytes(page.generation, this.#generation) ||
      page.pageCount !== this.#pageCount ||
      page.omittedCount !== this.#omittedCount ||
      !equalBytes(page.previousCommitment, this.#previousCommitment)
    ) {
      throw new CatalogProtocolError('Catalog page chain has a gap or generation splice')
    }
  }

  #validateEntries(page: CatalogPage): Uint8Array<ArrayBuffer> | undefined {
    const summary = ensureVerifiedPageSummary(
      page,
      this.#syntheticRootId,
      this.#checkPageUniqueness,
    )
    return this.#validateCachedBounds(summary)
  }

  #validateCachedBounds(cached: VerifiedPageSummary): Uint8Array<ArrayBuffer> | undefined {
    if (cached.firstEntryName === undefined) {
      return this.#lastEntryName
    }
    if (
      this.#lastEntryName !== undefined &&
      compareBytes(this.#lastEntryName, cached.firstEntryName) >= 0
    ) {
      throw new CatalogProtocolError('Catalog entries are not in strict canonical-name order')
    }
    return cached.lastEntryName
  }

  #commitAccepted(
    page: CatalogPage,
    nextSpoolBytes: number,
    nextEntryCount: number,
    nextLastName: Uint8Array<ArrayBuffer> | undefined,
  ): void {
    if (this.#generation === undefined) {
      this.#generation = page.generation.slice()
      this.#generationText = page.generationText
      this.#pageCount = page.pageCount
      this.#omittedCount = page.omittedCount
    }
    this.#previousCommitment = page.objectCommitment.slice()
    this.#lastEntryName = nextLastName
    this.#entryCount = nextEntryCount
    this.#spoolBytes = nextSpoolBytes
    this.#nextPageIndex += 1
    this.#terminal = page.terminal
  }
}

function checkPageEntriesUniqueness(entries: readonly CatalogEntry[]): void {
  const seenNodes = new Set<string>()
  const seenNames = new Set<string>()
  for (const entry of entries) {
    checkPageEntryUniqueness(entry, seenNodes, seenNames)
  }
}

function checkPageEntryUniqueness(
  entry: CatalogEntry,
  seenNodes: Set<string>,
  seenNames: Set<string>,
): void {
  if (seenNodes.has(entry.idText)) {
    throw new CatalogProtocolError('Catalog directory repeats a node identity')
  }
  const nameKey = catalogNameCollisionKey(entry.name)
  if (seenNames.has(nameKey)) {
    throw new CatalogProtocolError('Catalog directory repeats a portable sibling name')
  }
  seenNodes.add(entry.idText)
  seenNames.add(nameKey)
}

export function compareUtf8Bytes(left: string, right: string): number {
  return compareBytes(TEXT_ENCODER.encode(left), TEXT_ENCODER.encode(right))
}

function compareBytes(left: Uint8Array, right: Uint8Array): number {
  const length = Math.min(left.byteLength, right.byteLength)
  for (let index = 0; index < length; index += 1) {
    const difference = (left[index] ?? 0) - (right[index] ?? 0)
    if (difference !== 0) return difference
  }
  return left.byteLength - right.byteLength
}
