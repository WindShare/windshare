import { foldPortableName15, PINNED_CASE_FOLD_VERSION } from '../unicode/case-fold'
import {
  normalizeNFC15,
  PINNED_NORMALIZATION_VERSION,
} from '../unicode/unicode-normalization'

export const PATH_POLICY = 'windshare/path/v3-unicode-15.0.0'
export const PATH_POLICY_UNICODE_VERSION = PINNED_CASE_FOLD_VERSION
// Logical metadata budget; destination providers impose their own component limits.
export const CATALOG_NAME_BYTES = 4 * 1024
export const CATALOG_PATH_BYTES = 32 * 1024
export const CATALOG_PATH_DEPTH = 256

const TEXT_ENCODER = new TextEncoder()
const SNAPSHOTTED_CATALOG_PATHS = new WeakSet<readonly string[]>()
const FORMAT_CHARACTER_RANGES: readonly (readonly [number, number])[] = [
  [0x00ad, 0x00ad],
  [0x0600, 0x0605],
  [0x061c, 0x061c],
  [0x06dd, 0x06dd],
  [0x070f, 0x070f],
  [0x0890, 0x0891],
  [0x08e2, 0x08e2],
  [0x180e, 0x180e],
  [0x200b, 0x200f],
  [0x202a, 0x202e],
  [0x2060, 0x2064],
  [0x2066, 0x206f],
  [0xfeff, 0xfeff],
  [0xfff9, 0xfffb],
  [0x110bd, 0x110bd],
  [0x110cd, 0x110cd],
  [0x13430, 0x1343f],
  [0x1bca0, 0x1bca3],
  [0x1d173, 0x1d17a],
  [0xe0001, 0xe0001],
  [0xe0020, 0xe007f],
]
export function isCatalogName(name: string): boolean {
  if (
    name.length === 0 ||
    name.length > CATALOG_NAME_BYTES ||
    name === '.' ||
    name === '..' ||
    !isWellFormedUnicode(name) ||
    name.includes('/') ||
    name.includes('\\') ||
    TEXT_ENCODER.encode(name).byteLength > CATALOG_NAME_BYTES ||
    normalizeNFC15(name) !== name
  ) return false
  for (const character of name) {
    const scalar = character.codePointAt(0) ?? 0
    if (isControlOrFormatCharacter(scalar)) return false
  }
  return true
}

/** Field-owned encoding preserves frozen path identity across browser Unicode upgrades. */
export function encodeCatalogName(name: string): Uint8Array<ArrayBuffer> {
  if (typeof name !== 'string' || !isCatalogName(name)) {
    throw new TypeError('Catalog name violates the frozen path policy')
  }
  return TEXT_ENCODER.encode(name)
}

export function catalogNameCollisionKey(name: string): string {
  if (!isCatalogName(name)) throw new TypeError('Catalog name violates the frozen path policy')
  return foldPortableName15(name)
}

/** Canonicalizes a locally composed catalog path; wire entries remain single segments. */
export function canonicalizeCatalogPath(path: string): string {
  if (!isWellFormedUnicode(path)) throw new TypeError('Catalog path contains invalid Unicode')
  const canonical = normalizeNFC15(path)
  const segments = canonical.split('/')
  snapshotCatalogPath(segments)
  return segments.join('/')
}

/**
 * Validates one incremental path segment against depth, frozen-name, and
 * total UTF-8 byte limits in O(1) without re-validating ancestor segments.
 */
export function extendCatalogPathBytes(
  parentDepth: number,
  parentPathBytes: number,
  segment: string,
): number {
  const depth = parentDepth + 1
  if (depth > CATALOG_PATH_DEPTH || !isCatalogName(segment)) {
    throw new TypeError('Catalog path violates the frozen path policy')
  }
  const nextBytes =
    parentPathBytes + (parentDepth === 0 ? 0 : 1) + TEXT_ENCODER.encode(segment).byteLength
  if (nextBytes > CATALOG_PATH_BYTES) {
    throw new TypeError('Catalog path violates the frozen path policy')
  }
  return nextBytes
}

/** Validates an already segmented path without hiding traversal ownership in a joined string. */
export function snapshotCatalogPath(path: readonly string[]): readonly string[] {
  if (SNAPSHOTTED_CATALOG_PATHS.has(path)) return path
  if (!Array.isArray(path) || path.length === 0 || path.length > CATALOG_PATH_DEPTH) {
    throw new TypeError('Catalog path violates the frozen path policy')
  }
  let pathBytes = path.length - 1
  for (const segment of path) {
    if (!isCatalogName(segment)) {
      throw new TypeError('Catalog path violates the frozen path policy')
    }
    pathBytes += TEXT_ENCODER.encode(segment).byteLength
  }
  if (pathBytes > CATALOG_PATH_BYTES) {
    throw new TypeError('Catalog path violates the frozen path policy')
  }
  const snapshot = Object.freeze([...path])
  SNAPSHOTTED_CATALOG_PATHS.add(snapshot)
  return snapshot
}

export function catalogPathCollisionKey(path: string): string {
  const canonical = canonicalizeCatalogPath(path)
  return foldPortableName15(canonical)
}

function isWellFormedUnicode(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const unit = value.charCodeAt(index)
    if (unit >= 0xd800 && unit <= 0xdbff) {
      const next = value.charCodeAt(index + 1)
      if (!(next >= 0xdc00 && next <= 0xdfff)) return false
      index += 1
    } else if (unit >= 0xdc00 && unit <= 0xdfff) return false
  }
  return true
}

function isFormatCharacter(scalar: number): boolean {
  let low = 0
  let high = FORMAT_CHARACTER_RANGES.length
  while (low < high) {
    const middle = low + Math.floor((high - low) / 2)
    const range = FORMAT_CHARACTER_RANGES[middle]
    if (range === undefined) return false
    if (scalar < range[0]) high = middle
    else if (scalar > range[1]) low = middle + 1
    else return true
  }
  return false
}

function isControlOrFormatCharacter(scalar: number): boolean {
  // These format characters are part of ordinary words and emoji sequences.
  const softHyphen = 0x00ad
  const zeroWidthNonJoiner = 0x200c
  const zeroWidthJoiner = 0x200d
  if (scalar === softHyphen || scalar === zeroWidthNonJoiner || scalar === zeroWidthJoiner) return false
  return scalar <= 0x1f || (scalar >= 0x7f && scalar <= 0x9f) || isFormatCharacter(scalar)
}

if (
  PATH_POLICY !== `windshare/path/v3-unicode-${PINNED_CASE_FOLD_VERSION}` ||
  PINNED_NORMALIZATION_VERSION !== PINNED_CASE_FOLD_VERSION
) throw new Error('Catalog path policy does not match its pinned Unicode tables')
