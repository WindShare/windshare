import { CborError } from '../protocol/cbor'
import { catalogNameCollisionKey } from './path-policy'
import {
  decodeCatalogPayload,
  MAX_CATALOG_PAYLOAD_BYTES,
  type CatalogEntry,
  type CatalogPage,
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
 * Authenticates the optional single-page synthetic-root payload carried in
 * ServerHello against the same canonical catalog invariants enforced on live
 * LIST_CHILDREN responses before session installation.
 */
export async function decodePreloadedRootPage(
  payload: Uint8Array,
  descriptor: ShareDescriptor,
): Promise<CatalogPage> {
  if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
    throw new CborError('Preloaded synthetic-root payload exceeds its limit')
  }
  const opened = await decodeCatalogPayload(payload, descriptor, {
    directoryId: descriptor.syntheticRoot,
    pageIndex: 0,
  })
  if (opened.kind !== 'page') {
    throw new CborError('Preloaded synthetic-root payload must be a catalog page')
  }
  const { page } = opened
  if (
    page.pageIndex !== 0 ||
    page.pageCount !== 1 ||
    !page.terminal ||
    !page.previousCommitment.every((byte) => byte === 0)
  ) {
    throw new CborError('Preloaded synthetic-root payload must be a single terminal page')
  }
  validateRootEntries(page.entries, descriptor.syntheticRootId)
  return page
}

function validateRootEntries(entries: readonly CatalogEntry[], syntheticRootId: string): void {
  validateCatalogPageOrder(entries)
  const seenNodes = new Set<string>()
  const seenCollisionKeys = new Set<string>()
  for (const entry of entries) {
    if (entry.idText === syntheticRootId) {
      throw new CborError('Preloaded synthetic-root entry reuses the synthetic-root identity')
    }
    if (seenNodes.has(entry.idText)) {
      throw new CborError('Preloaded synthetic-root page contains duplicate node identities')
    }
    seenNodes.add(entry.idText)
    const collisionKey = catalogNameCollisionKey(entry.name)
    if (seenCollisionKeys.has(collisionKey)) {
      throw new CborError('Preloaded synthetic-root page contains colliding sibling names')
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
