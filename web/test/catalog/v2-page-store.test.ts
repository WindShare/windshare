import { describe, expect, it } from 'vitest'

import {
  catalogPageMetadataCharge,
  CatalogPageStoreError,
  DEFAULT_MEMORY_CATALOG_CACHE_BUDGET_LIMITS,
  MemoryCatalogPageStore,
} from '../../src/catalog/page-store'
import {
  type CatalogEntry,
  type CatalogPage,
  type DirectoryFailure,
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
} from '../../src/catalog/records'

function entry(id: number, name: string): CatalogEntry {
  const identity = new Uint8Array(16)
  identity[0] = id
  return { kind: 'file', id: identity, idText: `node-${id}`, name, expectedSize: 1n }
}

function page(index: number, directory: string, entries: readonly CatalogEntry[]): CatalogPage {
  const directoryId = new Uint8Array(16)
  directoryId[0] = directory.charCodeAt(0)
  const generation = new Uint8Array(16)
  generation[0] = 1
  return {
    shareInstance: new Uint8Array(16),
    directoryId,
    directoryIdText: directory,
    generation,
    generationText: 'generation',
    pageIndex: index,
    pageCount: 2,
    terminal: index === 1,
    previousCommitment: new Uint8Array(32),
    entries,
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 1_024,
  }
}

describe('v2 catalog page store', () => {
  it('computes bounded in-memory page metadata charges and rejects invalid footprints', () => {
    expect(DEFAULT_MEMORY_CATALOG_CACHE_BUDGET_LIMITS).toEqual({
      maxEntries: 524_288,
      maxMetadataBytes: 256 * 1024 * 1024,
    })
    expect(catalogPageMetadataCharge(page(0, 'root', [entry(1, 'first')]))).toBe(6_656)
    const maximumPageCharge = catalogPageMetadataCharge({
      ...page(0, 'root', Array.from(
        { length: CATALOG_PAGE_ENTRIES },
        () => entry(1, 'maximum'),
      )),
      encodedBytes: MAX_CATALOG_PAYLOAD_BYTES,
    })
    expect(maximumPageCharge).toBe(378_880)
    expect(() => catalogPageMetadataCharge({
      ...page(0, 'root', []),
      encodedBytes: 0,
    })).toThrow(/memory footprint/iu)
  })

  it('rejects full Unicode case-fold collisions across page boundaries', () => {
    const store = new MemoryCatalogPageStore()
    const staging = store.begin('root')
    staging.stage(page(0, 'root', [entry(1, 'STRASSE')]))

    expect(() => staging.stage(page(1, 'root', [entry(2, 'Straße')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'authenticated-ownership',
      }))
  })

  it('scopes portable names to their owning directory', () => {
    const store = new MemoryCatalogPageStore()
    store.begin('first').stage(page(0, 'first', [entry(1, 'Straße')]))
    expect(() => store.begin('second').stage(page(0, 'second', [entry(2, 'STRASSE')])))
      .not.toThrow()
  })
})

describe('v2 catalog page store transactions and budgets', () => {
  it('keeps failure authority independent of staging begin/abort and clears it on commit or clearFailure', () => {
    const store = new MemoryCatalogPageStore()
    const staging = store.begin('root')
    staging.stage(page(0, 'root', [entry(1, 'first')]))

    // Recording a failure (e.g. from concurrent browsePage) never wipes an active staging transaction.
    store.storeFailure({
      failure: directoryFailure('root', true),
      retryAtMilliseconds: 1_000,
    })
    expect(store.loadFailure('root')).toMatchObject({
      failure: { directoryIdText: 'root', retryable: true },
      retryAtMilliseconds: 1_000,
    })

    // Aborting staging releases staged ownership while leaving cached failure authority intact.
    staging.abort()
    expect(store.loadPage({
      directoryIdText: 'root',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    }, 0)).toBeUndefined()
    expect(() => store.begin('other').stage(page(0, 'other', [entry(1, 'first')]))).not.toThrow()
    expect(store.loadFailure('root')).toMatchObject({
      failure: { directoryIdText: 'root', retryable: true },
    })

    // Starting a new staging transaction does not prematurely clear failure before verification/commit.
    const retryStaging = store.begin('root')
    expect(store.loadFailure('root')).toBeDefined()
    store.clearFailure('root')
    expect(store.loadFailure('root')).toBeUndefined()

    // Committing a directory clears any failure and prevents subsequent storeFailure from overwriting it.
    store.storeFailure({
      failure: directoryFailure('root', true),
      retryAtMilliseconds: 2_000,
    })
    retryStaging.stage(page(0, 'root', [entry(2, 'second')]))
    retryStaging.commit({
      directoryIdText: 'root',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    expect(store.loadFailure('root')).toBeUndefined()
    store.storeFailure({
      failure: directoryFailure('root', true),
      retryAtMilliseconds: 3_000,
    })
    expect(store.loadFailure('root')).toBeUndefined()
  })

  it('keeps delimiter-bearing directory and generation scopes structurally distinct', () => {
    const store = new MemoryCatalogPageStore()
    const first = { ...page(0, 'a\0b', [entry(1, 'first')]), generationText: 'c' }
    const second = { ...page(0, 'a', [entry(2, 'second')]), generationText: 'b\0c' }
    store.begin('a\0b').stage(first)
    const secondStaging = store.begin('a')
    secondStaging.stage(second)
    secondStaging.abort()

    expect(store.loadPage({
      directoryIdText: 'a\0b',
      generationText: 'c',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    }, 0)).toMatchObject({ directoryIdText: 'a\0b', generationText: 'c' })
  })

  it('classifies invalid local cached state separately from authenticated ownership', () => {
    const store = new MemoryCatalogPageStore()
    expect(() => store.storeFailure({
      failure: directoryFailure('root', true),
      retryAtMilliseconds: null,
    })).toThrow(expect.objectContaining({
      name: 'CatalogPageStoreError',
      kind: 'local-storage',
    }))
  })

  it('enforces bounded in-memory budgets and reclaims charges on abort', () => {
    const first = page(0, 'first', [entry(1, 'alpha')])
    const singlePageBytes = catalogPageMetadataCharge(first)
    const store = new MemoryCatalogPageStore({
      maxEntries: 2,
      maxMetadataBytes: singlePageBytes * 2,
    })

    store.begin('first').stage(first)
    const secondStaging = store.begin('second')
    secondStaging.stage(page(0, 'second', [entry(2, 'beta')]))

    // Exceeding the entry/byte budget rejects atomically without claiming node or name ownership.
    expect(() => store.begin('third').stage(page(0, 'third', [entry(3, 'gamma')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
      }))

    secondStaging.abort()
    const thirdStaging = store.begin('third')
    expect(() => thirdStaging.stage(page(0, 'third', [entry(3, 'gamma')]))).not.toThrow()

    thirdStaging.abort()
    store.storeFailure({
      failure: directoryFailure('third', false),
      retryAtMilliseconds: null,
    })
    expect(() => store.begin('fourth').stage(page(0, 'fourth', [entry(4, 'delta')]))).not.toThrow()

    expect(() => new MemoryCatalogPageStore({ maxEntries: 0, maxMetadataBytes: singlePageBytes }))
      .toThrow(CatalogPageStoreError)
  })

  it('releases node ownership across all staged pages and generations of an aborted directory only', () => {
    const store = new MemoryCatalogPageStore()
    const alphaStaging = store.begin('alpha')
    alphaStaging.stage(page(0, 'alpha', [entry(1, 'one'), entry(2, 'two')]))
    alphaStaging.stage(page(1, 'alpha', [entry(3, 'three')]))
    alphaStaging.stage({ ...page(0, 'alpha', [entry(4, 'four')]), generationText: 'generation-2' })
    store.begin('beta').stage(page(0, 'beta', [entry(5, 'five')]))

    alphaStaging.abort()

    const gammaStaging = store.begin('gamma')
    expect(() => gammaStaging.stage(page(0, 'gamma', [
      entry(1, 'one'),
      entry(2, 'two'),
      entry(3, 'three'),
      entry(4, 'four'),
    ]))).not.toThrow()

    expect(() => gammaStaging.stage(page(1, 'gamma', [entry(5, 'five')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'authenticated-ownership',
      }))
  })

  it('avoids share-wide map scans when beginning new directories or aborting an existing one', () => {
    const store = new MemoryCatalogPageStore()
    const directoryCount = 200
    const entriesPerDirectory = 4
    let nextNodeId = 1
    let firstStaging!: ReturnType<MemoryCatalogPageStore['begin']>
    for (let dirIndex = 0; dirIndex < directoryCount; dirIndex += 1) {
      const directoryId = `dir-${dirIndex}`
      const entries = Array.from({ length: entriesPerDirectory }, (_, itemIndex) =>
        entry(nextNodeId++, `file-${itemIndex}`),
      )
      const staging = store.begin(directoryId)
      staging.stage(page(0, directoryId, entries))
      if (dirIndex === 0) firstStaging = staging
    }

    const beginFreshVisits = countMapIterations(() => {
      store.begin('brand-new-dir')
    })
    expect(beginFreshVisits).toBe(0)

    const abortExistingVisits = countMapIterations(() => {
      firstStaging.abort()
    })
    expect(abortExistingVisits).toBeLessThanOrEqual(4)
  })

  it('scopes staging transactions so stale aborts never clobber a newer transaction or committed directory', () => {
    const store = new MemoryCatalogPageStore()
    const first = store.begin('dir')
    first.stage(page(0, 'dir', [entry(1, 'alpha')]))

    // A replacement transaction supersedes `first` immediately; `first.abort()` becomes a no-op.
    const second = store.begin('dir')
    second.stage(page(0, 'dir', [entry(2, 'beta')]))
    first.abort()
    expect(() => first.stage(page(1, 'dir', [entry(3, 'gamma')]))).toThrow(CatalogPageStoreError)

    const committed = {
      directoryIdText: 'dir',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    }
    second.commit(committed)
    // Aborting after commit is also a no-op and never revokes the committed directory.
    second.abort()
    expect(store.loadDirectory('dir')).toEqual(committed)
    expect(store.loadPage(committed, 0)?.entries[0]?.name).toBe('beta')

    // Re-beginning explicitly resets the directory for fresh staging.
    const third = store.begin('dir')
    expect(() => third.stage(page(0, 'dir', [entry(4, 'delta')]))).not.toThrow()
  })

  it('supports wide directories and cumulative multi-directory browsing within default share budgets', () => {
    const wideStore = new MemoryCatalogPageStore()
    const widePages = 100
    let nextWideId = 1
    const wideStaging = wideStore.begin('wide-dir')
    for (let pageIndex = 0; pageIndex < widePages; pageIndex += 1) {
      const entries = Array.from({ length: CATALOG_PAGE_ENTRIES }, (_, slot) =>
        entry(nextWideId++, `file-${pageIndex}-${slot}`),
      )
      wideStaging.stage({
        ...page(pageIndex, 'wide-dir', entries),
        terminal: pageIndex === widePages - 1,
        encodedBytes: 16_384,
      })
    }
    wideStaging.commit({
      directoryIdText: 'wide-dir',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: widePages,
      entryCount: widePages * CATALOG_PAGE_ENTRIES,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    const loadedWide = wideStore.loadDirectory('wide-dir')
    expect(loadedWide?.entryCount).toBe(25_600)

    // With the calibrated 2 KiB in-memory per-page base, 20,000 small directories
    // (5 files each, 100,000 entries total) fit cleanly within the 256 MiB share
    // budget instead of tripping an artificial 16 KiB/page IndexedDB ceiling.
    const nestedStore = new MemoryCatalogPageStore()
    const smallDirectories = 20_000
    const entriesPerSmallDir = 5
    const encodedSmallPageBytes = 400
    let nextNestedId = 1
    for (let dirIndex = 0; dirIndex < smallDirectories; dirIndex += 1) {
      const dirId = `small-${dirIndex}`
      const entries = Array.from({ length: entriesPerSmallDir }, (_, slot) =>
        entry(nextNestedId++, `item-${slot}`),
      )
      nestedStore.begin(dirId).stage({
        ...page(0, dirId, entries),
        terminal: true,
        encodedBytes: encodedSmallPageBytes,
      })
    }
    expect(nestedStore.loadPage({
      directoryIdText: 'small-19999',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: entriesPerSmallDir,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    }, 0)).toBeDefined()
  })

  it('distinguishes oversized single-directory staging from a saturated committed store', () => {
    const oversizedStore = new MemoryCatalogPageStore({
      maxEntries: 10,
      maxMetadataBytes: 10_000,
    })
    const oversized = oversizedStore.begin('oversized')
    oversized.stage(page(0, 'oversized', [entry(1, 'a')]))
    expect(() => oversized.stage(page(1, 'oversized', [entry(2, 'b')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
        storeExhausted: false,
      }))

    // Uncommitted staging by another directory must not mark the store saturated.
    const sibling = oversizedStore.begin('sibling')
    expect(() => sibling.stage(page(0, 'sibling', [entry(3, 'c')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
        storeExhausted: false,
      }))

    oversized.abort()
    sibling.stage(page(0, 'sibling', [entry(3, 'c')]))
    sibling.commit({
      directoryIdText: 'sibling',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(3),
      generation: new Uint8Array(16).fill(4),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })

    // Once committed bytes leave less than one minimal page, further staging reports storeExhausted.
    const byteSaturatedStore = new MemoryCatalogPageStore({
      maxEntries: 10,
      maxMetadataBytes: 8_000,
    })
    const filled = byteSaturatedStore.begin('filled')
    filled.stage(page(0, 'filled', [entry(10, 'only')]))
    filled.commit({
      directoryIdText: 'filled',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(5),
      generation: new Uint8Array(16).fill(6),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    const blocked = byteSaturatedStore.begin('blocked')
    expect(() => blocked.stage({ ...page(0, 'blocked', []), encodedBytes: 1 }))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
        storeExhausted: true,
      }))

    // Reaching committed maxEntries also marks the store saturated until reset via begin/abort.
    const entrySaturatedStore = new MemoryCatalogPageStore({
      maxEntries: 2,
      maxMetadataBytes: 64_000,
    })
    const fullEntries = entrySaturatedStore.begin('full-entries')
    fullEntries.stage(page(0, 'full-entries', [entry(20, 'one'), entry(21, 'two')]))
    fullEntries.commit({
      directoryIdText: 'full-entries',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(7),
      generation: new Uint8Array(16).fill(8),
      pageCount: 1,
      entryCount: 2,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    })
    const nextDir = entrySaturatedStore.begin('next-dir')
    expect(() => nextDir.stage(page(0, 'next-dir', [entry(22, 'three')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
        storeExhausted: true,
      }))
    entrySaturatedStore.begin('full-entries').abort()
    expect(() => nextDir.stage(page(0, 'next-dir', [entry(22, 'three'), entry(23, 'four'), entry(24, 'five')])))
      .toThrow(expect.objectContaining({
        name: 'CatalogPageStoreError',
        kind: 'resource-limit',
        storeExhausted: false,
      }))
  })
})

describe('v2 catalog page store lifecycle', () => {
  it('clears all backing maps on close and rejects subsequent operations', () => {
    const store = new MemoryCatalogPageStore()
    const committedStaging = store.begin('committed')
    committedStaging.stage(page(0, 'committed', [entry(1, 'alpha')]))
    const committed = {
      directoryIdText: 'committed',
      generationText: 'generation',
      directoryId: new Uint8Array(16).fill(1),
      generation: new Uint8Array(16).fill(2),
      pageCount: 1,
      entryCount: 1,
      omittedCount: 0n,
      terminalCommitment: new Uint8Array(32),
    }
    committedStaging.commit(committed)

    const openStaging = store.begin('staged')
    openStaging.stage(page(0, 'staged', [entry(2, 'beta')]))

    expect(store.nodeOwner(entry(1, 'alpha').idText)).toBe('committed')
    expect(store.nodeOwner(entry(2, 'beta').idText)).toBe('staged')
    expect(store.nodeOwner(entry(99, 'missing').idText)).toBeUndefined()

    const abortedStaging = store.begin('aborted')
    abortedStaging.stage(page(0, 'aborted', [entry(4, 'delta')]))
    expect(store.nodeOwner(entry(4, 'delta').idText)).toBe('aborted')
    abortedStaging.abort()
    expect(store.nodeOwner(entry(4, 'delta').idText)).toBeUndefined()

    store.storeFailure({
      failure: directoryFailure('failed', false),
      retryAtMilliseconds: null,
    })

    expect(countClearedPopulatedMaps(() => store.close())).toBe(7)
    expect(countClearedPopulatedMaps(() => store.close())).toBe(0)

    const closedError = expect.objectContaining({
      name: 'CatalogPageStoreError',
      kind: 'local-storage',
    })
    expect(() => store.loadDirectory('committed')).toThrow(closedError)
    expect(() => store.loadFailure('failed')).toThrow(closedError)
    expect(() => store.loadPage(committed, 0)).toThrow(closedError)
    expect(() => store.nodeOwner(entry(1, 'alpha').idText)).toThrow(closedError)
    expect(() => store.begin('next')).toThrow(closedError)
    expect(() => openStaging.stage(page(0, 'staged', [entry(3, 'gamma')]))).toThrow(closedError)
    expect(() => openStaging.commit(committed)).toThrow(closedError)
    expect(() => openStaging.abort()).toThrow(closedError)
    expect(() => store.storeFailure({
      failure: directoryFailure('next', false),
      retryAtMilliseconds: null,
    })).toThrow(closedError)
    expect(() => store.clearFailure('failed')).toThrow(closedError)
  })
})

function countClearedPopulatedMaps(operation: () => void): number {
  let cleared = 0
  const originalClear = Map.prototype.clear
  Map.prototype.clear = function (this: Map<unknown, unknown>): void {
    if (this.size > 0) cleared += 1
    originalClear.call(this)
  }
  try {
    operation()
  } finally {
    Map.prototype.clear = originalClear
  }
  return cleared
}

function countMapIterations(operation: () => void): number {
  let visited = 0
  const originalIterator = Map.prototype[Symbol.iterator]
  const originalEntries = Map.prototype.entries
  const originalValues = Map.prototype.values
  const originalKeys = Map.prototype.keys
  const originalForEach = Map.prototype.forEach

  function wrap<T>(
    original: (this: Map<unknown, unknown>) => MapIterator<T>,
  ): (this: Map<unknown, unknown>) => MapIterator<T> {
    return function (this: Map<unknown, unknown>): MapIterator<T> {
      const inner = original.call(this)
      return (function* (): Generator<T, undefined, undefined> {
        for (const item of inner) {
          visited += 1
          yield item
        }
        return undefined
      })()
    }
  }

  Map.prototype[Symbol.iterator] = wrap(originalIterator)
  Map.prototype.entries = wrap(originalEntries)
  Map.prototype.values = wrap(originalValues)
  Map.prototype.keys = wrap(originalKeys)
  Map.prototype.forEach = function (callback, thisArg) {
    return originalForEach.call(this, (value, key, map) => {
      visited += 1
      callback.call(thisArg, value, key, map)
    })
  }
  try {
    operation()
  } finally {
    Map.prototype[Symbol.iterator] = originalIterator
    Map.prototype.entries = originalEntries
    Map.prototype.values = originalValues
    Map.prototype.keys = originalKeys
    Map.prototype.forEach = originalForEach
  }
  return visited
}

function directoryFailure(directoryIdText: string, retryable: boolean): DirectoryFailure {
  return Object.freeze({
    shareInstance: new Uint8Array(16).fill(1),
    directoryId: new Uint8Array(16).fill(2),
    directoryIdText,
    attemptId: new Uint8Array(16).fill(3),
    attemptIdText: 'attempt',
    code: retryable ? 0x2007 : 0x2006,
    kind: retryable ? 'retryable' : 'permanent',
    retryable,
    ...(retryable ? { retryAfterMilliseconds: 250 } : {}),
  })
}
