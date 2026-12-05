import { describe, expect, it } from 'vitest'

import {
  canonicalizeCatalogPath,
  catalogNameCollisionKey,
  catalogPathCollisionKey,
  isCatalogName,
  CATALOG_NAME_BYTES,
  CATALOG_PATH_BYTES,
  CATALOG_PATH_DEPTH,
  PATH_POLICY,
  PATH_POLICY_UNICODE_VERSION,
} from '../../src/catalog/path-policy'
import { loadVectorFile } from '../vectors'

interface PathPolicyVector {
  readonly name: string
  readonly input?: string
  readonly expected?: 'valid' | 'invalid-path'
  readonly canonical?: string
  readonly collisionKey?: string
  readonly collisionGroup?: string
  readonly policyVersion?: string
  readonly unicodeVersion?: string
  readonly rejectedFormatRanges?: readonly (readonly [string, string])[]
}

const vectors = loadVectorFile(
  new URL('../../../core/testvectors/path-policy.json', import.meta.url),
).cases as unknown as readonly PathPolicyVector[]

describe('logical catalog path policy', () => {
  it('pins Unicode 15 NFC and full-fold collision identity', () => {
    const version = vectors.find((vector) => vector.name === 'policy-version')
    expect(PATH_POLICY).toBe(version?.policyVersion)
    expect(PATH_POLICY_UNICODE_VERSION).toBe(version?.unicodeVersion)
    expect(isCatalogName('Ångström')).toBe(true)
    expect(catalogNameCollisionKey('Straße')).toBe(catalogNameCollisionKey('STRASSE'))
    expect(catalogNameCollisionKey('Ångström')).toBe('ångström')
  })

  it.each(vectors.filter((vector) => vector.expected === 'valid'))(
    'reproduces the catalog path vector: $name',
    (vector) => {
      const canonical = canonicalizeCatalogPath(vector.input ?? '')
      expect(canonical).toBe(vector.canonical)
      expect(catalogPathCollisionKey(canonical)).toBe(vector.collisionKey)
    },
  )

  it.each(vectors.filter((vector) => vector.expected === 'invalid-path'))(
    'rejects the hostile catalog path vector: $name',
    (vector) => {
      expect(() => canonicalizeCatalogPath(vector.input ?? '')).toThrow(TypeError)
    },
  )

  it('rejects every shared Unicode 15 Cf range while preserving textual joiners and soft hyphen', () => {
    const entry = vectors.find((vector) => vector.name === 'rejected-format-ranges')
    const ranges = entry?.rejectedFormatRanges ?? []
    expect(ranges.length).toBeGreaterThan(0)
    const parseScalar = (raw: string): number => {
      expect(raw.startsWith('U+')).toBe(true)
      return Number.parseInt(raw.slice(2), 16)
    }
    for (const [startHex, endHex] of ranges) {
      const start = parseScalar(startHex)
      const end = parseScalar(endHex)
      expect(start).toBeLessThanOrEqual(end)
      for (let scalar = start; scalar <= end; scalar += 1) {
        expect(isCatalogName(`a${String.fromCodePoint(scalar)}b`)).toBe(false)
      }
    }
    for (const allowed of [0x00ad, 0x200c, 0x200d]) {
      expect(isCatalogName(`a${String.fromCodePoint(allowed)}b`)).toBe(true)
    }
  })

  it('keeps every declared collision group internally consistent', () => {
    const groups = new Map<string, Set<string>>()
    for (const vector of vectors) {
      if (vector.collisionGroup === undefined || vector.collisionKey === undefined) continue
      const keys = groups.get(vector.collisionGroup) ?? new Set<string>()
      keys.add(vector.collisionKey)
      groups.set(vector.collisionGroup, keys)
    }
    for (const keys of groups.values()) expect(keys.size).toBe(1)
  })

  it.each([
    '',
    '.',
    '..',
    '/absolute',
    'a/b',
    'a\\b',
    'safe\u007fname',
    'zero\u200bwidth',
    'A\u030a',
    String.fromCharCode(0xd800),
  ])('rejects a invalid catalog segment: %j', (name) => {
    expect(isCatalogName(name)).toBe(false)
    expect(() => catalogNameCollisionKey(name)).toThrow(TypeError)
  })

  it('bounds canonical names by UTF-8 bytes rather than UTF-16 units', () => {
    expect(isCatalogName('界'.repeat(Math.floor(CATALOG_NAME_BYTES / 3)))).toBe(true)
    expect(isCatalogName('界'.repeat(Math.floor(CATALOG_NAME_BYTES / 3) + 1))).toBe(false)
  })

  it('enforces the shared protocol path depth and byte boundaries', () => {
    const maximumDepth = Array.from({ length: CATALOG_PATH_DEPTH }, () => 'a').join('/')
    expect(canonicalizeCatalogPath(maximumDepth)).toBe(maximumDepth)
    expect(() => canonicalizeCatalogPath(`${maximumDepth}/a`)).toThrow(TypeError)

    const maximumBytes = [
      ...Array.from({ length: 127 }, () => 'a'.repeat(255)),
      'a'.repeat(252),
      'b',
      'c',
    ].join('/')
    expect(new TextEncoder().encode(maximumBytes)).toHaveLength(CATALOG_PATH_BYTES)
    expect(canonicalizeCatalogPath(maximumBytes)).toBe(maximumBytes)
    const overBytes = [
      ...Array.from({ length: 127 }, () => 'a'.repeat(255)),
      'a'.repeat(253),
      'b',
      'c',
    ].join('/')
    expect(() => canonicalizeCatalogPath(overBytes))
      .toThrow(TypeError)
  })
})
