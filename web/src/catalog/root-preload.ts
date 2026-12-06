import { encodeBase64Url, equalBytes } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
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
  type ShareDescriptor,
} from './records'

const TEXT_ENCODER = new TextEncoder()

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
      throw new CborError('Catalog entries are not in strict canonical-name order')
    }
    last = encoded
  }
  return last
}

/**
 * Maps a preload-admission failure onto the structured handshake diagnostic
 * vocabulary without leaking catalog store types into the session layer.
 */
export function classifyPreloadedRootFailure(error: unknown): 'catalog_invalid' | 'budget_exceeded' {
  return error instanceof CatalogPageStoreError && error.kind === 'resource-limit'
    ? 'budget_exceeded'
    : 'catalog_invalid'
}

/**
 * Authenticates and commits the optional single-page synthetic-root payload
 * carried in ServerHello in a single pass so session handshakes stay free of
 * catalog decoding and CatalogPageStore enforces ownership/collision/budget
 * invariants once.
 */
export async function admitPreloadedRootPayload(
  store: CatalogPageStore,
  descriptor: ShareDescriptor,
  payload: Uint8Array,
  signal?: AbortSignal,
): Promise<CommittedDirectory> {
  signal?.throwIfAborted()
  // Raw authenticated identities are the authority; derive the canonical store
  // key from syntheticRoot bytes to match CatalogClient.loadDirectory().
  if (
    descriptor.syntheticRoot.byteLength !== CATALOG_IDENTITY_BYTES ||
    !descriptor.syntheticRoot.some((byte) => byte !== 0)
  ) {
    throw new TypeError(`directory ID must be a nonzero ${CATALOG_IDENTITY_BYTES}-byte identity`)
  }
  const rootIdText = encodeBase64Url(descriptor.syntheticRoot)
  const existing = await store.loadDirectory(rootIdText)
  signal?.throwIfAborted()
  const cachedFailure = existing === undefined
    ? await store.loadFailure(rootIdText)
    : undefined
  signal?.throwIfAborted()
  if (existing !== undefined || cachedFailure !== undefined) {
    throw new CatalogPageStoreError(
      'authenticated-ownership',
      'Preloaded synthetic-root directory is already loaded',
    )
  }
  if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
    throw new CborError('Preloaded synthetic-root payload exceeds its limit')
  }
  const opened = await decodeCatalogPayload(payload, descriptor, {
    directoryId: descriptor.syntheticRoot,
    pageIndex: 0,
  })
  signal?.throwIfAborted()
  if (opened.kind !== 'page') {
    throw new CborError('Preloaded synthetic-root payload must be a catalog page')
  }
  const { page } = opened
  if (
    !equalBytes(page.shareInstance, descriptor.shareInstance) ||
    !equalBytes(page.directoryId, descriptor.syntheticRoot) ||
    page.directoryIdText !== rootIdText ||
    page.pageIndex !== 0 ||
    page.pageCount !== 1 ||
    !page.terminal ||
    !page.previousCommitment.every((byte) => byte === 0)
  ) {
    throw new CborError('Preloaded synthetic-root payload must be a single terminal page')
  }
  if (page.entries.some((entry) => entry.idText === rootIdText)) {
    throw new CborError('Preloaded synthetic-root entry reuses the synthetic-root identity')
  }
  validateCatalogPageOrder(page.entries)

  await store.begin(rootIdText)
  try {
    signal?.throwIfAborted()
    try {
      await store.stage(page)
    } catch (error) {
      if (error instanceof CatalogPageStoreError && error.kind === 'authenticated-ownership') {
        // Duplicate node identities and portable sibling-name collisions in a
        // ServerHello preload are sender protocol violations, so surface them
        // as CborError to keep initial-join recovery fail-closed.
        throw new CborError(error.message, { cause: error })
      }
      throw error
    }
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
    await store.abort(rootIdText).catch((cleanupError: unknown) => {
      throw new AggregateError(
        [error, cleanupError],
        'Preloaded synthetic-root admission and staging cleanup failed',
        { cause: error },
      )
    })
    throw error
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
