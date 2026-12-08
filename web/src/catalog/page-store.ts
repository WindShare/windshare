import { catalogNameCollisionKey } from './path-policy'
import {
  CATALOG_IDENTITY_BYTES,
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogPage,
  type DirectoryFailure,
} from './records'

// Bounds the in-memory JS page object, fixed identity typed arrays, and
// per-directory map slots without inheriting IndexedDB's 16 KiB record floor.
const CATALOG_PAGE_RECORD_BASE_BYTES = 2 * 1024
const CATALOG_ENTRY_RECORD_BYTES = 512
const CATALOG_AUTHENTICATED_BYTES_MULTIPLIER = 4
// Minimum metadata footprint of any legal catalog page (base overhead plus a
// 1-byte authenticated payload; zero-byte pages are rejected as invalid).
const MIN_CATALOG_PAGE_METADATA_BYTES =
  CATALOG_PAGE_RECORD_BASE_BYTES + CATALOG_AUTHENTICATED_BYTES_MULTIPLIER
const MAX_SHARE_CATALOG_ENTRIES = 4_194_304
const MAX_SHARE_CATALOG_METADATA_BYTES = 2 * 1024 * 1024 * 1024

export interface CommittedDirectory {
  readonly directoryIdText: string
  readonly generationText: string
  /** Raw authenticated identities are the authority; text is only a display/key projection. */
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly generation: Uint8Array<ArrayBuffer>
  readonly pageCount: number
  readonly entryCount: number
  readonly omittedCount: bigint
  readonly terminalCommitment: Uint8Array<ArrayBuffer>
}

export interface CachedDirectoryFailure {
  readonly failure: DirectoryFailure
  /** Null denotes a permanent authenticated failure. */
  readonly retryAtMilliseconds: number | null
}

export interface CatalogDirectoryStaging {
  stage(page: CatalogPage): void
  commit(directory: CommittedDirectory): void
  abort(): void
}

export interface CatalogPageStore {
  loadDirectory(directoryIdText: string): CommittedDirectory | undefined
  loadFailure(directoryIdText: string): CachedDirectoryFailure | undefined
  loadPage(directory: CommittedDirectory, pageIndex: number): CatalogPage | undefined
  /**
   * Returns the owning directory ID text for a node currently tracked by a
   * committed or actively staged directory, or `undefined` when unowned.
   */
  nodeOwner(nodeIdText: string): string | undefined
  begin(directoryIdText: string): CatalogDirectoryStaging
  storeFailure(cached: CachedDirectoryFailure): void
  clearFailure(directoryIdText: string): void
  close(): void
}

export type CatalogPageStoreErrorKind =
  | 'authenticated-ownership'
  | 'resource-limit'
  | 'local-storage'

export interface CatalogPageStoreErrorOptions extends ErrorOptions {
  readonly storeExhausted?: boolean
}

export class CatalogPageStoreError extends Error {
  readonly kind: CatalogPageStoreErrorKind
  readonly storeExhausted: boolean

  constructor(
    kind: CatalogPageStoreErrorKind,
    message: string,
    options?: CatalogPageStoreErrorOptions,
  ) {
    super(message, options)
    this.name = 'CatalogPageStoreError'
    this.kind = kind
    this.storeExhausted = options?.storeExhausted ?? false
  }
}

export interface MemoryCatalogCacheBudgetLimits {
  readonly maxEntries: number
  readonly maxMetadataBytes: number
}

// Bounds in-tab heap usage per live share; committed directories stay intact
// for progressive discovery and replay until the share closes. Under the
// default per-page metadata charge, maxMetadataBytes (256 MiB) is the binding
// ceiling while maxEntries guards custom budget configurations.
export const DEFAULT_MEMORY_CATALOG_CACHE_BUDGET_LIMITS: MemoryCatalogCacheBudgetLimits = Object.freeze({
  maxEntries: 524_288,
  maxMetadataBytes: 256 * 1024 * 1024,
})

interface DirectoryBudgetCharge {
  entries: number
  metadataBytes: number
}

export function catalogPageMetadataCharge(page: CatalogPage): number {
  if (
    !Number.isSafeInteger(page.encodedBytes) ||
    page.encodedBytes <= 0 ||
    page.encodedBytes > MAX_CATALOG_PAYLOAD_BYTES ||
    page.entries.length > CATALOG_PAGE_ENTRIES
  ) {
    throw new CatalogPageStoreError('local-storage', 'Catalog page has an invalid memory footprint')
  }
  // Account for the decoded page object alongside node/name ownership index entries.
  return CATALOG_PAGE_RECORD_BASE_BYTES +
    page.entries.length * CATALOG_ENTRY_RECORD_BYTES +
    page.encodedBytes * CATALOG_AUTHENTICATED_BYTES_MULTIPLIER
}

export class MemoryCatalogPageStore implements CatalogPageStore {
  readonly #limits: MemoryCatalogCacheBudgetLimits
  readonly #directories = new Map<string, CommittedDirectory>()
  readonly #failures = new Map<string, CachedDirectoryFailure>()
  readonly #pages = new Map<string, Map<string, Map<number, CatalogPage>>>()
  readonly #nodeOwners = new Map<string, string>()
  readonly #nameOwners = new Map<string, Map<string, string>>()
  readonly #directoryCharges = new Map<string, DirectoryBudgetCharge>()
  readonly #activeStaging = new Map<string, symbol>()
  #entries = 0
  #metadataBytes = 0
  #committedEntries = 0
  #committedMetadataBytes = 0
  #closed = false

  constructor(limits: MemoryCatalogCacheBudgetLimits = DEFAULT_MEMORY_CATALOG_CACHE_BUDGET_LIMITS) {
    this.#limits = validateMemoryBudgetLimits(limits)
  }

  loadDirectory(directoryIdText: string): CommittedDirectory | undefined {
    this.#requireOpen()
    return this.#directories.get(directoryIdText)
  }

  loadFailure(directoryIdText: string): CachedDirectoryFailure | undefined {
    this.#requireOpen()
    const cached = this.#failures.get(directoryIdText)
    return cached === undefined ? undefined : snapshotCachedFailure(cached)
  }

  loadPage(
    directory: CommittedDirectory,
    pageIndex: number,
  ): CatalogPage | undefined {
    this.#requireOpen()
    return this.#pages.get(directory.directoryIdText)?.get(directory.generationText)?.get(pageIndex)
  }

  nodeOwner(nodeIdText: string): string | undefined {
    this.#requireOpen()
    return this.#nodeOwners.get(nodeIdText)
  }

  begin(directoryIdText: string): CatalogDirectoryStaging {
    this.#requireOpen()
    this.#clearDirectoryPagesAndOwnership(directoryIdText)
    const token = Symbol('catalog-staging')
    this.#activeStaging.set(directoryIdText, token)
    return {
      stage: (page) => this.#stage(directoryIdText, token, page),
      commit: (directory) => this.#commit(directoryIdText, token, directory),
      abort: () => this.#abortStaging(directoryIdText, token),
    }
  }

  storeFailure(cached: CachedDirectoryFailure): void {
    this.#requireOpen()
    requireCachedFailure(cached)
    // Never overwrite a committed directory and never clobber a concurrent
    // loadDirectory staging transaction; callers with staging call staging.abort() explicitly.
    if (this.#directories.has(cached.failure.directoryIdText)) return
    this.#failures.set(cached.failure.directoryIdText, snapshotCachedFailure(cached))
  }

  clearFailure(directoryIdText: string): void {
    this.#requireOpen()
    this.#failures.delete(directoryIdText)
  }

  #stage(directoryIdText: string, token: symbol, page: CatalogPage): void {
    this.#requireOpen()
    if (page.directoryIdText !== directoryIdText) {
      throw new CatalogPageStoreError('local-storage', 'Staged page directory does not match staging transaction')
    }
    if (this.#directories.has(directoryIdText)) {
      throw ownershipFailure('Catalog directory is already committed')
    }
    if (this.#activeStaging.get(directoryIdText) !== token) {
      throw new CatalogPageStoreError('local-storage', 'Catalog staging transaction is no longer active')
    }
    const pendingNodes = new Set<string>()
    const pendingNames = new Set<string>()
    const ownedNames = this.#nameOwners.get(directoryIdText)
    if (this.#pages.get(directoryIdText)?.get(page.generationText)?.has(page.pageIndex)) {
      throw ownershipFailure('Catalog page is already staged')
    }
    for (const entry of page.entries) {
      const owner = this.#nodeOwners.get(entry.idText)
      if (owner !== undefined && owner !== directoryIdText) {
        throw ownershipFailure('Catalog node identity is already owned by another directory')
      }
      if (owner !== undefined || pendingNodes.has(entry.idText)) {
        throw ownershipFailure('Catalog directory repeats a node identity')
      }
      const nameKey = catalogNameCollisionKey(entry.name)
      if (ownedNames?.has(nameKey) === true || pendingNames.has(nameKey)) {
        throw ownershipFailure('Catalog directory repeats a portable sibling name')
      }
      pendingNodes.add(entry.idText)
      pendingNames.add(nameKey)
    }
    const entryCharge = page.entries.length
    const metadataChargeBytes = catalogPageMetadataCharge(page)
    if (
      this.#entries + entryCharge > this.#limits.maxEntries ||
      this.#metadataBytes + metadataChargeBytes > this.#limits.maxMetadataBytes
    ) {
      // Distinguish a truly saturated store from a single oversized directory
      // whose staged pages will be reclaimed by abort(). Checking committed totals
      // avoids false saturation from concurrent uncommitted staging.
      const storeExhausted =
        this.#committedEntries >= this.#limits.maxEntries ||
        this.#limits.maxMetadataBytes - this.#committedMetadataBytes < MIN_CATALOG_PAGE_METADATA_BYTES
      throw new CatalogPageStoreError(
        'resource-limit',
        'Catalog cache exceeded its share entry or metadata budget',
        { storeExhausted },
      )
    }
    for (const node of pendingNodes) this.#nodeOwners.set(node, directoryIdText)
    const names = ownedNames ?? new Map<string, string>()
    for (const name of pendingNames) names.set(name, page.generationText)
    this.#nameOwners.set(directoryIdText, names)
    const generations = this.#pages.get(directoryIdText) ?? new Map()
    const pages = generations.get(page.generationText) ?? new Map()
    pages.set(page.pageIndex, page)
    generations.set(page.generationText, pages)
    this.#pages.set(directoryIdText, generations)
    const charge = this.#directoryCharges.get(directoryIdText) ?? { entries: 0, metadataBytes: 0 }
    charge.entries += entryCharge
    charge.metadataBytes += metadataChargeBytes
    this.#directoryCharges.set(directoryIdText, charge)
    this.#entries += entryCharge
    this.#metadataBytes += metadataChargeBytes
  }

  #commit(directoryIdText: string, token: symbol, directory: CommittedDirectory): void {
    this.#requireOpen()
    if (directory.directoryIdText !== directoryIdText) {
      throw new CatalogPageStoreError('local-storage', 'Committed directory does not match staging transaction')
    }
    if (this.#activeStaging.get(directoryIdText) !== token) {
      throw new CatalogPageStoreError('local-storage', 'Catalog staging transaction is no longer active')
    }
    const snapshot = snapshotDirectory(directory)
    this.#activeStaging.delete(directoryIdText)
    this.#failures.delete(directoryIdText)
    // Sibling name collision checks only span pages staged for one generation;
    // releasing the transient index avoids retaining duplicate name maps after commit.
    this.#nameOwners.delete(directoryIdText)
    const wasCommitted = this.#directories.has(directoryIdText)
    this.#directories.set(directoryIdText, snapshot)
    if (!wasCommitted) {
      const charge = this.#directoryCharges.get(directoryIdText)
      if (charge !== undefined) {
        this.#committedEntries += charge.entries
        this.#committedMetadataBytes += charge.metadataBytes
      }
    }
  }

  #abortStaging(directoryIdText: string, token: symbol): void {
    this.#requireOpen()
    if (this.#activeStaging.get(directoryIdText) !== token) return
    this.#clearDirectoryPagesAndOwnership(directoryIdText)
  }

  #clearDirectoryPagesAndOwnership(directoryIdText: string): void {
    const wasCommitted = this.#directories.delete(directoryIdText)
    this.#activeStaging.delete(directoryIdText)
    this.#releaseDirectoryPages(directoryIdText)
    this.#nameOwners.delete(directoryIdText)
    const charge = this.#directoryCharges.get(directoryIdText)
    if (charge !== undefined) {
      this.#entries = Math.max(0, this.#entries - charge.entries)
      this.#metadataBytes = Math.max(0, this.#metadataBytes - charge.metadataBytes)
      if (wasCommitted) {
        this.#committedEntries = Math.max(0, this.#committedEntries - charge.entries)
        this.#committedMetadataBytes = Math.max(0, this.#committedMetadataBytes - charge.metadataBytes)
      }
      this.#directoryCharges.delete(directoryIdText)
    }
  }

  #releaseDirectoryPages(directoryIdText: string): void {
    const generations = this.#pages.get(directoryIdText)
    if (generations === undefined) return
    // Node ownership is recorded atomically alongside staged pages in stage(),
    // so releasing via #pages avoids scanning the share-wide #nodeOwners map.
    for (const pages of generations.values()) {
      for (const page of pages.values()) {
        for (const entry of page.entries) {
          this.#nodeOwners.delete(entry.idText)
        }
      }
    }
    this.#pages.delete(directoryIdText)
  }

  close(): void {
    if (this.#closed) return
    this.#closed = true
    // Release all cached pages and ownership indexes immediately so a retained
    // reference cannot pin up to the 256 MiB share budget after close.
    this.#directories.clear()
    this.#failures.clear()
    this.#pages.clear()
    this.#nodeOwners.clear()
    this.#nameOwners.clear()
    this.#directoryCharges.clear()
    this.#activeStaging.clear()
    this.#entries = 0
    this.#metadataBytes = 0
    this.#committedEntries = 0
    this.#committedMetadataBytes = 0
  }

  #requireOpen(): void {
    if (this.#closed) {
      throw new CatalogPageStoreError('local-storage', 'Catalog page store is closed')
    }
  }
}

function validateMemoryBudgetLimits(
  limits: MemoryCatalogCacheBudgetLimits,
): MemoryCatalogCacheBudgetLimits {
  if (
    !Number.isSafeInteger(limits.maxEntries) ||
    limits.maxEntries <= 0 ||
    !Number.isSafeInteger(limits.maxMetadataBytes) ||
    limits.maxMetadataBytes <= 0 ||
    limits.maxEntries > MAX_SHARE_CATALOG_ENTRIES ||
    limits.maxMetadataBytes > MAX_SHARE_CATALOG_METADATA_BYTES
  ) {
    throw new CatalogPageStoreError(
      'local-storage',
      'Memory catalog cache limits must be positive and within the share ceiling',
    )
  }
  return Object.freeze({ ...limits })
}

function snapshotDirectory(directory: CommittedDirectory): CommittedDirectory {
  const directoryId = requireCatalogIdentity(directory.directoryId, 'directory ID')
  const generation = requireCatalogIdentity(directory.generation, 'directory generation')
  return Object.freeze({
    directoryIdText: directory.directoryIdText,
    generationText: directory.generationText,
    directoryId,
    generation,
    pageCount: directory.pageCount,
    entryCount: directory.entryCount,
    omittedCount: directory.omittedCount,
    terminalCommitment: directory.terminalCommitment.slice(),
  })
}

function requireCatalogIdentity(
  value: Uint8Array<ArrayBuffer>,
  label: string,
): Uint8Array<ArrayBuffer> {
  if (!(value instanceof Uint8Array) || value.byteLength !== CATALOG_IDENTITY_BYTES ||
      value.every((byte) => byte === 0)) {
    throw new CatalogPageStoreError(
      'authenticated-ownership',
      `${label} is not a non-zero ${CATALOG_IDENTITY_BYTES}-byte identity`,
    )
  }
  return value.slice()
}

function snapshotCachedFailure(cached: CachedDirectoryFailure): CachedDirectoryFailure {
  requireCachedFailure(cached)
  const failure = cached.failure
  return Object.freeze({
    failure: Object.freeze({
      shareInstance: failure.shareInstance.slice(),
      directoryId: failure.directoryId.slice(),
      directoryIdText: failure.directoryIdText,
      attemptId: failure.attemptId.slice(),
      attemptIdText: failure.attemptIdText,
      code: failure.code,
      kind: failure.kind,
      retryable: failure.retryable,
      ...(failure.retryAfterMilliseconds === undefined
        ? {}
        : { retryAfterMilliseconds: failure.retryAfterMilliseconds }),
    }),
    retryAtMilliseconds: cached.retryAtMilliseconds,
  })
}

function requireCachedFailure(cached: CachedDirectoryFailure): void {
  const retryAt = cached.retryAtMilliseconds
  if (
    cached.failure.directoryIdText.length === 0 ||
    (cached.failure.retryable && (retryAt === null || !Number.isFinite(retryAt))) ||
    (!cached.failure.retryable && retryAt !== null)
  ) {
    throw new CatalogPageStoreError(
      'local-storage',
      'Cached directory failure has inconsistent retry authority',
    )
  }
}

function ownershipFailure(message: string): CatalogPageStoreError {
  return new CatalogPageStoreError('authenticated-ownership', message)
}
