import type {
  CatalogClient,
  CatalogDiscoveryPageOwnership,
  CatalogDiscoverySession,
  CatalogScanOptions,
} from '../../src/catalog/client'
import type { CommittedDirectory } from '../../src/catalog/page-store'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../../src/catalog/records'
import type { BlockRangeReader } from '../../src/content/broker'
import { FileGeometry, type ByteRange } from '../../src/content/geometry'
import type { FileRevisionDescriptor } from '../../src/content/records'
import type { RevisionReader } from '../../src/content/session-services'
import { encodeBase64Url } from '../../src/crypto/bytes'
import type { TransferOutputFile } from '../../src/transfer/output-port'

export function gate() {
  let resolve!: () => void
  const promise = new Promise<void>(done => { resolve = done })
  return { promise, resolve }
}

export function outputFile(overrides: Partial<TransferOutputFile>): TransferOutputFile {
  return {
    completedRanges: [], writeAt: async () => undefined, checkpoint: async () => 'saved',
    pause: async () => undefined, commit: async () => undefined, abort: async () => undefined,
    ...overrides,
  }
}

const NOOP_DISCOVERY_OWNERSHIP: CatalogDiscoveryPageOwnership = Object.freeze({
  claimEntry: () => undefined,
})

export function mockDiscoveryCatalog(methods: {
  readonly loadDirectory: CatalogDiscoverySession['loadDirectory']
  readonly page: CatalogDiscoverySession['page']
  readonly scanDirectoryUnordered?: (
    directoryId: Uint8Array,
    onPage: (page: CatalogPage) => 'continue' | 'stop',
    options?: CatalogScanOptions,
  ) => Promise<void>
  readonly findEntry?: CatalogDiscoverySession['findEntry']
}): CatalogClient {
  const scan = methods.scanDirectoryUnordered ?? (async () => {
    throw new Error('unexpected scanDirectoryUnordered')
  })
  const findEntry: CatalogDiscoverySession['findEntry'] = methods.findEntry ?? (async (directoryId, name, options) => {
    let matched: { readonly entry: CatalogEntry; readonly page: CatalogPage } | undefined
    await scan(
      directoryId,
      (page) => {
        const entry = page.entries.find(candidate => candidate.name === name)
        if (entry === undefined) return 'continue'
        matched = { entry, page }
        return 'stop'
      },
      options,
    )
    if (matched === undefined) return undefined
    return Object.freeze({
      entry: matched.entry,
      page: matched.page,
      claim: async () => undefined,
    })
  })
  return Object.freeze({
    loadDirectory: methods.loadDirectory,
    page: methods.page,
    scanDirectoryUnordered: scan,
    createDiscoverySession(): CatalogDiscoverySession {
      return Object.freeze<CatalogDiscoverySession>({
        loadDirectory: (directoryId, options) => this.loadDirectory(directoryId, options),
        page: (directory, pageIndex, signal) => this.page(directory, pageIndex, signal),
        scanDirectoryUnordered: (directoryId, onPage, options) =>
          this.scanDirectoryUnordered(directoryId, (page: CatalogPage) => onPage(page, NOOP_DISCOVERY_OWNERSHIP), options),
        findEntry,
        completeDirectoryScan: () => undefined,
      })
    },
  }) as unknown as CatalogClient
}

export function id(seed: number): Uint8Array<ArrayBuffer> {
  // Folder workloads exceed 256 files. Reusing an ID would alias unrelated broker reads.
  const value = new Uint8Array(16)
  new DataView(value.buffer).setUint32(0, seed, true)
  return value
}

export function makeShareFixture(files: readonly {
  readonly seed: number
  readonly name: string
  readonly bytes: Uint8Array<ArrayBuffer>
  readonly revSeed?: number
  readonly missing?: boolean
}[]) {
  const shareInstance = id(1)
  const rootId = id(2)
  const entries: CatalogEntry[] = files.map(file => Object.freeze({
    kind: 'file' as const,
    id: id(file.seed),
    idText: encodeBase64Url(id(file.seed)),
    name: file.name,
    expectedSize: BigInt(file.bytes.byteLength),
  }))
  const committed: CommittedDirectory = Object.freeze({
    directoryId: rootId,
    directoryIdText: encodeBase64Url(rootId),
    generation: id(3),
    generationText: encodeBase64Url(id(3)),
    pageCount: 1,
    entryCount: entries.length,
    omittedCount: 0n,
    terminalCommitment: new Uint8Array(32),
  })
  const page: CatalogPage = Object.freeze({
    shareInstance,
    directoryId: rootId,
    directoryIdText: committed.directoryIdText,
    generation: committed.generation,
    generationText: committed.generationText,
    pageIndex: 0,
    pageCount: 1,
    terminal: true,
    previousCommitment: new Uint8Array(32),
    entries: Object.freeze(entries),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 64,
  })
  const descriptor: ShareDescriptor = Object.freeze({
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    syntheticRoot: rootId,
    syntheticRootId: committed.directoryIdText,
  }) as unknown as ShareDescriptor
  const catalog = mockDiscoveryCatalog({
    loadDirectory: async () => committed,
    page: async () => page,
    scanDirectoryUnordered: async (_dirId, onPage) => {
      onPage(page)
    },
  })

  const byId = new Map(files.map(file => [encodeBase64Url(id(file.seed)), file]))
  const openedFileIds: string[] = []
  const revisions: RevisionReader = {
    open: async (fileId: Uint8Array) => {
      const key = encodeBase64Url(fileId)
      openedFileIds.push(key)
      const file = byId.get(key)
      if (file === undefined || file.missing) throw new Error('missing file')
      const rev = id(file.revSeed ?? (file.seed + 50))
      const revDesc: FileRevisionDescriptor = Object.freeze({
        shareInstance,
        shareInstanceId: descriptor.shareInstanceId,
        fileId: id(file.seed),
        fileIdText: key,
        fileRevision: rev,
        fileRevisionText: encodeBase64Url(rev),
        exactSize: BigInt(file.bytes.byteLength),
        geometry: new FileGeometry(BigInt(file.bytes.byteLength), 8n),
      })
      return Object.freeze({
        descriptor: revDesc,
        leaseId: id(99),
        release: async () => undefined,
      })
    },
  }
  const readRanges: ByteRange[] = []
  const broker: BlockRangeReader = {
    readRange: async function* (revDesc, _leaseId, span) {
      readRanges.push(span)
      const file = byId.get(revDesc.fileIdText)!
      for (let pos = span.start; pos < span.end; pos += 4n) {
        const end = pos + 4n < span.end ? pos + 4n : span.end
        yield Object.freeze({
          offset: pos,
          data: file.bytes.subarray(Number(pos), Number(end)),
        })
      }
    },
  }
  return { descriptor, catalog, entries: page.entries, revisions, broker, readRanges, openedFileIds }
}

const DEFAULT_TREE_FILE_BYTES = new Uint8Array([1, 2, 3, 4])

export function makeDirectoryTreeFixture(options: Readonly<{
  rootEntries: readonly CatalogEntry[]
  failLoad?: (dirIdText: string) => unknown
  failOpenFile?: (fileIdText: string) => unknown
  emptySubdirId?: Uint8Array<ArrayBuffer>
  fileBytes?: Uint8Array<ArrayBuffer>
}>) {
  const fileBytes = options.fileBytes ?? DEFAULT_TREE_FILE_BYTES
  const shareInstance = id(1)
  const rootId = id(2)
  const rootIdText = encodeBase64Url(rootId)
  const generation = id(3)
  const committed: CommittedDirectory = Object.freeze({
    directoryId: rootId,
    directoryIdText: rootIdText,
    generation,
    generationText: encodeBase64Url(generation),
    pageCount: 1,
    entryCount: options.rootEntries.length,
    omittedCount: 0n,
    terminalCommitment: new Uint8Array(32),
  })
  const rootPage: CatalogPage = Object.freeze({
    shareInstance,
    directoryId: rootId,
    directoryIdText: rootIdText,
    generation,
    generationText: committed.generationText,
    pageIndex: 0,
    pageCount: 1,
    terminal: true,
    previousCommitment: new Uint8Array(32),
    entries: Object.freeze([...options.rootEntries]),
    omittedCount: 0n,
    objectCommitment: new Uint8Array(32),
    encodedBytes: 64,
  })
  const emptySubdirText = options.emptySubdirId === undefined ? undefined : encodeBase64Url(options.emptySubdirId)
  const emptySubdirCommitted: CommittedDirectory | undefined = options.emptySubdirId === undefined
    ? undefined
    : Object.freeze({
        directoryId: options.emptySubdirId,
        directoryIdText: emptySubdirText!,
        generation: id(4),
        generationText: encodeBase64Url(id(4)),
        pageCount: 1,
        entryCount: 0,
        omittedCount: 0n,
        terminalCommitment: new Uint8Array(32),
      })
  const emptySubdirPage: CatalogPage | undefined = options.emptySubdirId === undefined
    ? undefined
    : Object.freeze({
        shareInstance,
        directoryId: options.emptySubdirId,
        directoryIdText: emptySubdirText!,
        generation: id(4),
        generationText: encodeBase64Url(id(4)),
        pageIndex: 0,
        pageCount: 1,
        terminal: true,
        previousCommitment: new Uint8Array(32),
        entries: Object.freeze([]),
        omittedCount: 0n,
        objectCommitment: new Uint8Array(32),
        encodedBytes: 32,
      })
  const descriptor = Object.freeze({
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    syntheticRoot: rootId,
    syntheticRootId: rootIdText,
  }) as unknown as ShareDescriptor
  const catalog = mockDiscoveryCatalog({
    loadDirectory: async (directoryId: Uint8Array) => {
      const key = encodeBase64Url(directoryId)
      const failure = options.failLoad?.(key)
      if (failure !== undefined) throw failure
      if (key === rootIdText) return committed
      if (emptySubdirCommitted !== undefined && key === emptySubdirText) return emptySubdirCommitted
      throw new Error(`unexpected directory load ${key}`)
    },
    page: async (dir: CommittedDirectory) => {
      if (emptySubdirPage !== undefined && dir.directoryIdText === emptySubdirText) return emptySubdirPage
      return rootPage
    },
  })
  const revisions: RevisionReader = Object.freeze({
    open: async (fileId: Uint8Array) => {
      const key = encodeBase64Url(fileId)
      const failure = options.failOpenFile?.(key)
      if (failure !== undefined) throw failure
      return Object.freeze({
        descriptor: Object.freeze({
          shareInstance,
          shareInstanceId: encodeBase64Url(shareInstance),
          fileId: fileId.slice(),
          fileIdText: key,
          fileRevision: id(60),
          fileRevisionText: encodeBase64Url(id(60)),
          exactSize: BigInt(fileBytes.byteLength),
          geometry: new FileGeometry(BigInt(fileBytes.byteLength), 1024n),
        }),
        leaseId: id(61),
        release: async () => undefined,
      })
    },
  })
  const broker: BlockRangeReader = Object.freeze({
    readRange: async function* () {
      yield Object.freeze({ offset: 0n, data: fileBytes })
    },
  })
  return { descriptor, catalog, revisions, broker }
}
