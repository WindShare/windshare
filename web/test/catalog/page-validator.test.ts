import { describe, expect, it } from 'vitest'

import { CatalogProtocolError } from '../../src/catalog/errors'
import {
  DirectoryPageChainValidator,
  validateCatalogPageIntrinsic,
} from '../../src/catalog/page-validator'
import type { CatalogEntry, CatalogPage } from '../../src/catalog/records'

const SYNTHETIC_ROOT_ID = 'root-synthetic-a'

function makeFrozenEntry(seed: number, name: string, idText = `node-${seed}`): CatalogEntry {
  const id = new Uint8Array(16)
  id[0] = (seed & 0xff) || 1
  id[1] = (seed >>> 8) & 0xff
  id[2] = 1
  return Object.freeze({
    kind: 'file',
    id,
    idText,
    name,
    expectedSize: 16n,
  })
}

function makeFrozenPage(options: {
  readonly pageIndex: number
  readonly pageCount: number
  readonly previousCommitment: Uint8Array<ArrayBuffer>
  readonly commitmentByte: number
  readonly entries: readonly CatalogEntry[]
  readonly freezeEntries?: boolean
  readonly freezePage?: boolean
}): CatalogPage {
  const shareInstance = new Uint8Array(16)
  shareInstance[0] = 1
  const directoryId = new Uint8Array(16)
  directoryId[0] = 2
  const generation = new Uint8Array(16)
  generation[0] = 3
  const objectCommitment = new Uint8Array(32)
  objectCommitment[0] = options.commitmentByte
  const entries = options.freezeEntries === false ? [...options.entries] : Object.freeze([...options.entries])
  const page: CatalogPage = {
    shareInstance,
    directoryId,
    directoryIdText: 'dir-1',
    generation,
    generationText: 'gen-1',
    pageIndex: options.pageIndex,
    pageCount: options.pageCount,
    terminal: options.pageIndex + 1 === options.pageCount,
    previousCommitment: options.previousCommitment,
    entries,
    omittedCount: 0n,
    objectCommitment,
    encodedBytes: 256,
  }
  return options.freezePage === false ? page : Object.freeze(page)
}

describe('DirectoryPageChainValidator memoization invariants', () => {
  it('still rejects forked commitment chains when replaying already-memoized frozen pages', () => {
    const zero = new Uint8Array(32)
    const page0A = makeFrozenPage({
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: zero,
      commitmentByte: 0x10,
      entries: [makeFrozenEntry(1, 'alpha.txt')],
    })
    const page0B = makeFrozenPage({
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: zero,
      commitmentByte: 0x20,
      entries: [makeFrozenEntry(2, 'alpha.txt')],
    })
    const page1B = makeFrozenPage({
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: page0B.objectCommitment,
      commitmentByte: 0x21,
      entries: [makeFrozenEntry(3, 'beta.txt')],
    })

    // Warm memoization for both page0A and page1B on their own valid chains.
    const chainA = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    chainA.accept(page0A)
    const chainB = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    chainB.accept(page0B)
    chainB.accept(page1B)

    // Splicing memoized page1B onto page0A must still fail commitment linkage.
    const spliced = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    spliced.accept(page0A)
    expect(() => spliced.accept(page1B)).toThrow(CatalogProtocolError)
    expect(() => spliced.accept(page1B)).toThrow('gap or generation splice')
  })

  it('still enforces cross-page canonical sort boundaries on memoized frozen pages', () => {
    const zero = new Uint8Array(32)
    const page0Small = makeFrozenPage({
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: zero,
      commitmentByte: 0x30,
      entries: [makeFrozenEntry(1, 'a.txt')],
    })
    const page0Large = makeFrozenPage({
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: zero,
      commitmentByte: 0x30,
      entries: [makeFrozenEntry(1, 'z.txt')],
    })
    const page1 = makeFrozenPage({
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: page0Small.objectCommitment,
      commitmentByte: 0x31,
      entries: [makeFrozenEntry(2, 'm.txt')],
    })

    // Warm memoization of page1 on a valid ascending chain.
    const valid = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    valid.accept(page0Small)
    valid.accept(page1)

    // Replaying memoized page1 after a page ending with 'z.txt' must still reject order inversion.
    const inverted = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    inverted.accept(page0Large)
    expect(() => inverted.accept(page1)).toThrow(CatalogProtocolError)
    expect(() => inverted.accept(page1)).toThrow('strict canonical-name order')
  })

  it('does not bypass uniqueness checks when upgrading from checkPageUniqueness=false to true', () => {
    // 'Alpha.txt' < 'alpha.txt' in UTF-8 bytes, but collides under Unicode 15 case folding.
    const collidingPage = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      commitmentByte: 0x40,
      entries: [
        makeFrozenEntry(1, 'Alpha.txt'),
        makeFrozenEntry(2, 'alpha.txt'),
      ],
    })

    const orderOnly = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: false })
    orderOnly.accept(collidingPage)

    const withUniqueness = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    expect(() => withUniqueness.accept(collidingPage)).toThrow(CatalogProtocolError)
    expect(() => withUniqueness.accept(collidingPage)).toThrow('portable sibling name')
  })

  it('scopes memoization to syntheticRootId and skips memoization for unfrozen pages', () => {
    const page = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      commitmentByte: 0x50,
      entries: [makeFrozenEntry(1, 'file.txt', 'root-synthetic-b')],
    })

    const validatorA = new DirectoryPageChainValidator({ syntheticRootId: 'root-synthetic-a', checkPageUniqueness: true })
    validatorA.accept(page)

    const validatorB = new DirectoryPageChainValidator({ syntheticRootId: 'root-synthetic-b', checkPageUniqueness: true })
    expect(() => validatorB.accept(page)).toThrow(CatalogProtocolError)
    expect(() => validatorB.accept(page)).toThrow('synthetic-root identity')

    // Unfrozen entries must never be memoized so post-accept mutations cannot evade validation.
    const mutableEntry = {
      kind: 'file' as const,
      id: new Uint8Array(16).fill(1),
      idText: 'node-mutable',
      name: 'a.txt',
      expectedSize: 1n,
    }
    const unfrozenEntryPage = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      commitmentByte: 0x51,
      entries: [mutableEntry, makeFrozenEntry(2, 'b.txt')],
    })
    const first = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    first.accept(unfrozenEntryPage)

    mutableEntry.name = 'z.txt'
    const second = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    expect(() => second.accept(unfrozenEntryPage)).toThrow(CatalogProtocolError)
    expect(() => second.accept(unfrozenEntryPage)).toThrow('strict canonical-name order')
  })

  it('accepts memoized empty terminal pages repeatedly', () => {
    const emptyPage = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: new Uint8Array(32),
      commitmentByte: 0x60,
      entries: [],
    })
    const first = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    first.accept(emptyPage)
    expect(first.terminal).toBe(true)
    expect(first.entryCount).toBe(0)

    const second = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    second.accept(emptyPage)
    expect(second.terminal).toBe(true)
    expect(second.entryCount).toBe(0)
  })

  it('shares memoization between validateCatalogPageIntrinsic and DirectoryPageChainValidator while rejecting intrinsic violations', () => {
    const zero = new Uint8Array(32)
    const rootReuse = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: zero,
      commitmentByte: 0x70,
      entries: [makeFrozenEntry(1, 'a.txt', SYNTHETIC_ROOT_ID)],
    })
    expect(() => validateCatalogPageIntrinsic(rootReuse, SYNTHETIC_ROOT_ID, true)).toThrow('synthetic-root identity')

    const unsorted = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: zero,
      commitmentByte: 0x71,
      entries: [makeFrozenEntry(1, 'z.txt'), makeFrozenEntry(2, 'a.txt')],
    })
    expect(() => validateCatalogPageIntrinsic(unsorted, SYNTHETIC_ROOT_ID, true)).toThrow('strict canonical-name order')

    const duplicateNode = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: zero,
      commitmentByte: 0x72,
      entries: [makeFrozenEntry(1, 'a.txt', 'dup-node'), makeFrozenEntry(2, 'b.txt', 'dup-node')],
    })
    expect(() => validateCatalogPageIntrinsic(duplicateNode, SYNTHETIC_ROOT_ID, true)).toThrow('repeats a node identity')

    const collidingName = makeFrozenPage({
      pageIndex: 0,
      pageCount: 1,
      previousCommitment: zero,
      commitmentByte: 0x73,
      entries: [makeFrozenEntry(1, 'README.txt'), makeFrozenEntry(2, 'readme.txt')],
    })
    validateCatalogPageIntrinsic(collidingName, SYNTHETIC_ROOT_ID, false)
    expect(() => validateCatalogPageIntrinsic(collidingName, SYNTHETIC_ROOT_ID, true)).toThrow('portable sibling name')

    // Warming memoization via validateCatalogPageIntrinsic still enforces cross-page order in the chain validator.
    const page0 = makeFrozenPage({
      pageIndex: 0,
      pageCount: 2,
      previousCommitment: zero,
      commitmentByte: 0x74,
      entries: [makeFrozenEntry(1, 'z.txt')],
    })
    const page1 = makeFrozenPage({
      pageIndex: 1,
      pageCount: 2,
      previousCommitment: page0.objectCommitment,
      commitmentByte: 0x75,
      entries: [makeFrozenEntry(2, 'a.txt')],
    })
    validateCatalogPageIntrinsic(page0, SYNTHETIC_ROOT_ID, true)
    validateCatalogPageIntrinsic(page1, SYNTHETIC_ROOT_ID, true)
    const chain = new DirectoryPageChainValidator({ syntheticRootId: SYNTHETIC_ROOT_ID, checkPageUniqueness: true })
    chain.accept(page0)
    expect(() => chain.accept(page1)).toThrow('strict canonical-name order')
  })
})
