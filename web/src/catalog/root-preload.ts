import { encodeBase64Url, equalBytes } from '../crypto/bytes'
import { ProtocolViolationError } from '../protocol/error'
import { catalogNameCollisionKey } from './path-policy'
import {
  CatalogPageStoreError,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import {
  CATALOG_IDENTITY_BYTES,
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogEntry,
  type CatalogPage,
  type ShareDescriptor,
} from './records'

const TEXT_ENCODER = new TextEncoder()

/**
 * Raised when an authenticated catalog payload or directory page violates
 * catalog-layer protocol invariants (canonical entry ordering, synthetic-root
 * non-cycle, unique node identities, portable sibling names, or single-page
 * preload shape) rather than low-level CBOR wire encoding.
 */
export class CatalogProtocolError extends ProtocolViolationError {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'CatalogProtocolError'
  }
}

/**
 * Validates strict UTF-8 byte order for a single catalog page, optionally
 * continuing from the last entry name of the preceding page. Shared between
 * handshake root-preload admission and live LIST_CHILDREN validation.
 */
export function validateCatalogPageOrder(
  entries: readonly CatalogEntry[],
  previous?: Uint8Array<ArrayBuffer>,
): Uint8Array<ArrayBuffer> | undefined {
  let last = previous
  for (const entry of entries) {
    const encoded = TEXT_ENCODER.encode(entry.name)
    if (last !== undefined && compareBytes(last, encoded) >= 0) {
      throw new CatalogProtocolError('Catalog entries are not in strict canonical-name order')
    }
    last = encoded
  }
  return last
}

/**
 * Authenticates and validates the optional single-page synthetic-root payload
 * carried in ServerHello without touching local catalog storage. Keeping
 * handshake admission pure ensures every non-cancel failure is a genuine remote
 * protocol violation (`ProtocolViolationError`: `CborError` or
 * `CatalogProtocolError`) rather than a local store or budget fault.
 */
export async function decodePreloadedRootPage(
  descriptor: ShareDescriptor,
  payload: Uint8Array,
  signal?: AbortSignal,
): Promise<CatalogPage> {
  signal?.throwIfAborted()
  const rootIdText = requireSyntheticRootId(descriptor.syntheticRoot)
  // The tighter 16 KiB handshake frame ceiling is enforced in session/transcript
  // before decryption; keep catalog/ decoupled from session/ and enforce the
  // catalog-layer page payload ceiling here.
  if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
    throw new CatalogProtocolError('Preloaded synthetic-root payload exceeds its limit')
  }
  const opened = await decodeCatalogPayload(payload, descriptor, {
    directoryId: descriptor.syntheticRoot,
    pageIndex: 0,
  })
  signal?.throwIfAborted()
  if (opened.kind !== 'page') {
    throw new CatalogProtocolError('Preloaded synthetic-root payload must be a catalog page')
  }
  const { page } = opened
  if (!matchesPreloadedRootPage(page, descriptor, rootIdText)) {
    throw new CatalogProtocolError('Preloaded synthetic-root payload must be a single terminal page')
  }
  validateRootEntries(page.entries, rootIdText)
  return page
}

/**
 * Commits an already-validated single-page synthetic root into the catalog
 * store after handshake selection wins, keeping local storage and cache-budget
 * failures outside handshake diagnostics and initial-join network recovery.
 * Reuses an already-committed directory idempotently when its identity,
 * generation, counts, and terminal commitment match the preloaded page;
 * conflicting state or cached failures still fail fast as local-storage errors.
 */
export async function seedPreloadedRootPage(
  store: CatalogPageStore,
  descriptor: ShareDescriptor,
  page: CatalogPage,
  signal?: AbortSignal,
): Promise<CommittedDirectory> {
  signal?.throwIfAborted()
  const rootIdText = requireSyntheticRootId(descriptor.syntheticRoot)
  if (!matchesPreloadedRootPage(page, descriptor, rootIdText)) {
    throw new TypeError('Preloaded synthetic-root page does not match share identity')
  }
  const existing = await store.loadDirectory(rootIdText)
  signal?.throwIfAborted()
  if (existing !== undefined) {
    if (matchesCommittedRootDirectory(existing, page, rootIdText)) {
      return existing
    }
    // A conflicting committed directory reflects local store state, not a
    // remote authenticated-ownership violation by the sender.
    throw new CatalogPageStoreError(
      'local-storage',
      'Preloaded synthetic-root directory conflicts with an already-loaded directory',
    )
  }
  const cachedFailure = await store.loadFailure(rootIdText)
  signal?.throwIfAborted()
  if (cachedFailure !== undefined) {
    throw new CatalogPageStoreError(
      'local-storage',
      'Preloaded synthetic-root directory already has a cached failure',
    )
  }

  await store.begin(rootIdText)
  try {
    signal?.throwIfAborted()
    await store.stage(page)
    signal?.throwIfAborted()
    const committed: CommittedDirectory = Object.freeze({
      directoryIdText: rootIdText,
      generationText: page.generationText,
      directoryId: page.directoryId.slice(),
      generation: page.generation.slice(),
      pageCount: 1,
      entryCount: page.entries.length,
      omittedCount: page.omittedCount,
      terminalCommitment: page.objectCommitment.slice(),
    })
    await store.commit(committed)
    return committed
  } catch (error) {
    // Preserve the primary storage or cancellation error if rollback also fails.
    await store.abort(rootIdText).catch(() => undefined)
    throw error
  }
}

function requireSyntheticRootId(syntheticRoot: Uint8Array): string {
  // Raw authenticated identities are the authority; derive the canonical store
  // key from syntheticRoot bytes to match CatalogClient.loadDirectory().
  if (
    syntheticRoot.byteLength !== CATALOG_IDENTITY_BYTES ||
    !syntheticRoot.some((byte) => byte !== 0)
  ) {
    throw new TypeError(`directory ID must be a nonzero ${CATALOG_IDENTITY_BYTES}-byte identity`)
  }
  return encodeBase64Url(syntheticRoot)
}

function matchesCommittedRootDirectory(
  existing: CommittedDirectory,
  page: CatalogPage,
  rootIdText: string,
): boolean {
  return (
    existing.directoryIdText === rootIdText &&
    existing.generationText === page.generationText &&
    equalBytes(existing.directoryId, page.directoryId) &&
    equalBytes(existing.generation, page.generation) &&
    existing.pageCount === 1 &&
    existing.entryCount === page.entries.length &&
    existing.omittedCount === page.omittedCount &&
    equalBytes(existing.terminalCommitment, page.objectCommitment)
  )
}

function matchesPreloadedRootPage(
  page: CatalogPage,
  descriptor: ShareDescriptor,
  rootIdText: string,
): boolean {
  return (
    equalBytes(page.shareInstance, descriptor.shareInstance) &&
    equalBytes(page.directoryId, descriptor.syntheticRoot) &&
    page.directoryIdText === rootIdText &&
    page.pageIndex === 0 &&
    page.pageCount === 1 &&
    page.terminal &&
    page.previousCommitment.every((byte) => byte === 0)
  )
}

function validateRootEntries(entries: readonly CatalogEntry[], rootIdText: string): void {
  validateCatalogPageOrder(entries)
  const seenNodes = new Set<string>()
  const seenCollisionKeys = new Set<string>()
  for (const entry of entries) {
    if (entry.idText === rootIdText) {
      throw new CatalogProtocolError('Preloaded synthetic-root entry reuses the synthetic-root identity')
    }
    if (seenNodes.has(entry.idText)) {
      throw new CatalogProtocolError('Preloaded synthetic-root page contains duplicate node identities')
    }
    seenNodes.add(entry.idText)
    const collisionKey = catalogNameCollisionKey(entry.name)
    if (seenCollisionKeys.has(collisionKey)) {
      throw new CatalogProtocolError('Preloaded synthetic-root page contains colliding sibling names')
    }
    seenCollisionKeys.add(collisionKey)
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
