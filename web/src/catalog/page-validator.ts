import { equalBytes } from '../crypto/bytes'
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

export class CatalogPageValidationError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'CatalogPageValidationError'
  }
}

export interface DirectoryPageChainValidatorOptions {
  readonly syntheticRootId: string
  /**
   * Enforce per-directory node and portable sibling-name uniqueness inside the
   * validator. Browse cursors enable this because they bypass CatalogPageStore
   * staging; full directory loads delegate uniqueness checks to CatalogPageStore
   * so cross-directory ownership is checked in one place without duplicate maps.
   */
  readonly checkUniqueness?: boolean
}

/**
 * Incrementally validates a directory generation's cross-page protocol
 * invariants (chain linkage, strict UTF-8 entry order, spool/entry limits, and
 * optional intra-directory node/name uniqueness) without retaining page bodies.
 */
export class DirectoryPageChainValidator {
  readonly #syntheticRootId: string
  readonly #checkUniqueness: boolean
  #generation: Uint8Array<ArrayBuffer> | undefined
  #generationText = ''
  #pageCount = 0
  #nextPageIndex = 0
  #previousCommitment: Uint8Array<ArrayBuffer> = ZERO_COMMITMENT.slice()
  #lastEntryName: Uint8Array<ArrayBuffer> | undefined
  #entryCount = 0
  #spoolBytes = 0
  #terminal = false
  #seenNodes: Set<string> | undefined
  #seenNames: Set<string> | undefined

  constructor(options: DirectoryPageChainValidatorOptions) {
    this.#syntheticRootId = options.syntheticRootId
    this.#checkUniqueness = options.checkUniqueness ?? false
    if (this.#checkUniqueness) {
      this.#seenNodes = new Set()
      this.#seenNames = new Set()
    }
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

  get nextPageIndex(): number {
    return this.#nextPageIndex
  }

  get entryCount(): number {
    return this.#entryCount
  }

  get terminal(): boolean {
    return this.#terminal
  }

  accept(page: CatalogPage): void {
    if (this.#terminal) {
      throw new CatalogPageValidationError('Catalog page follows the terminal page')
    }
    this.#validateHeader(page)
    const nextSpoolBytes = this.#spoolBytes + page.encodedBytes
    if (nextSpoolBytes > MAXIMUM_CATALOG_SPOOL_BYTES) {
      throw new CatalogPageValidationError('Catalog payload exceeded its spool admission')
    }
    const nextEntryCount = this.#entryCount + page.entries.length
    if (nextEntryCount > CATALOG_DIRECTORY_ENTRIES) {
      throw new CatalogPageValidationError('Catalog directory exceeds its entry limit')
    }
    const { nextLastName, pendingNodes, pendingNames } = this.#validateEntries(page.entries)
    this.#commitAccepted(page, nextSpoolBytes, nextEntryCount, nextLastName, pendingNodes, pendingNames)
  }

  #validateHeader(page: CatalogPage): void {
    if (page.pageIndex !== this.#nextPageIndex) {
      throw new CatalogPageValidationError('Catalog page chain has a gap or generation splice')
    }
    if (this.#generation === undefined) {
      if (page.pageIndex !== 0 || page.pageCount > MAXIMUM_DIRECTORY_PAGES) {
        throw new CatalogPageValidationError('Catalog directory exceeds its page limit')
      }
      if (!equalBytes(page.previousCommitment, ZERO_COMMITMENT)) {
        throw new CatalogPageValidationError('Catalog page chain has a gap or generation splice')
      }
      return
    }
    if (
      !equalBytes(page.generation, this.#generation) ||
      page.pageCount !== this.#pageCount ||
      !equalBytes(page.previousCommitment, this.#previousCommitment)
    ) {
      throw new CatalogPageValidationError('Catalog page chain has a gap or generation splice')
    }
  }

  #validateEntries(entries: readonly CatalogEntry[]): {
    readonly nextLastName: Uint8Array<ArrayBuffer> | undefined
    readonly pendingNodes: Set<string> | undefined
    readonly pendingNames: Set<string> | undefined
  } {
    const pendingNodes = this.#checkUniqueness ? new Set<string>() : undefined
    const pendingNames = this.#checkUniqueness ? new Set<string>() : undefined
    let last = this.#lastEntryName
    for (const entry of entries) {
      if (entry.idText === this.#syntheticRootId) {
        // Every ordinary node is claimed by one parent entry; accepting the
        // synthetic root as a child would create an unarbitratable root cycle.
        throw new CatalogPageValidationError('Catalog entry reuses the synthetic-root identity')
      }
      const encoded = TEXT_ENCODER.encode(entry.name)
      if (last !== undefined && compareBytes(last, encoded) >= 0) {
        throw new CatalogPageValidationError('Catalog entries are not in strict canonical-name order')
      }
      last = encoded
      if (pendingNodes !== undefined && pendingNames !== undefined) {
        this.#checkEntryUniqueness(entry, pendingNodes, pendingNames)
      }
    }
    return { nextLastName: last, pendingNodes, pendingNames }
  }

  #checkEntryUniqueness(
    entry: CatalogEntry,
    pendingNodes: Set<string>,
    pendingNames: Set<string>,
  ): void {
    if (this.#seenNodes?.has(entry.idText) === true || pendingNodes.has(entry.idText)) {
      throw new CatalogPageValidationError('Catalog directory repeats a node identity')
    }
    const nameKey = catalogNameCollisionKey(entry.name)
    if (this.#seenNames?.has(nameKey) === true || pendingNames.has(nameKey)) {
      throw new CatalogPageValidationError('Catalog directory repeats a portable sibling name')
    }
    pendingNodes.add(entry.idText)
    pendingNames.add(nameKey)
  }

  #commitAccepted(
    page: CatalogPage,
    nextSpoolBytes: number,
    nextEntryCount: number,
    nextLastName: Uint8Array<ArrayBuffer> | undefined,
    pendingNodes: Set<string> | undefined,
    pendingNames: Set<string> | undefined,
  ): void {
    if (this.#generation === undefined) {
      this.#generation = page.generation.slice()
      this.#generationText = page.generationText
      this.#pageCount = page.pageCount
    }
    this.#previousCommitment = page.objectCommitment.slice()
    this.#lastEntryName = nextLastName
    this.#entryCount = nextEntryCount
    this.#spoolBytes = nextSpoolBytes
    this.#nextPageIndex += 1
    this.#terminal = page.terminal
    if (this.#terminal) {
      // Uniqueness checks end once the generation reaches its terminal page;
      // drop transient sets immediately so completed validators hold O(1) memory.
      this.#seenNodes = undefined
      this.#seenNames = undefined
      return
    }
    if (pendingNodes !== undefined && this.#seenNodes !== undefined) {
      for (const node of pendingNodes) this.#seenNodes.add(node)
    }
    if (pendingNames !== undefined && this.#seenNames !== undefined) {
      for (const name of pendingNames) this.#seenNames.add(name)
    }
  }
}

function compareBytes(left: Uint8Array, right: Uint8Array): number {
  const length = Math.min(left.byteLength, right.byteLength)
  for (let index = 0; index < length; index += 1) {
    const difference = (left[index] ?? 0) - (right[index] ?? 0)
    if (difference !== 0) return difference
  }
  return left.byteLength - right.byteLength
}
