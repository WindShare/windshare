import { describe, expect, it } from 'vitest'
import { WorkspaceTask } from '../../src/application/receive/execution-state'
import { DirectoryFailureError } from '../../src/catalog/client'
import type { CommittedDirectory } from '../../src/catalog/page-store'
import {
  DIRECTORY_FAILURE_CODE_PERMANENT,
  DIRECTORY_FAILURE_CODE_PERMISSION,
  DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT,
  DIRECTORY_FAILURE_CODE_STALE,
  type CatalogEntry,
  type CatalogPage,
  type DirectoryFailure,
  type ShareDescriptor,
} from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import {
  REVISION_CODE_BUSY,
  REVISION_CODE_DRIFT,
  REVISION_CODE_NOT_FOUND,
  REVISION_CODE_STALE,
  REVISION_CODE_UNREADABLE,
} from '../../src/content/flow'
import { FileGeometry } from '../../src/content/geometry'
import type { FileRevisionDescriptor } from '../../src/content/records'
import { RemoteOperationError } from '../../src/content/session-operations'
import {
  RemoteRevisionError,
  RevisionReopenedDuringRecoveryError,
} from '../../src/content/session-services'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { PreviewRevisionChangedError, PreviewRuntimeError } from '../../src/preview/preview'
import { createReceivedProtocolError } from '../../src/session/diagnostics'
import {
  createProtocolOperationIdentity,
  createProtocolSessionIdentity,
} from '../../src/session/identities'
import {
  FaultDomain,
  FaultScope,
  SourceFaultCode,
  TransferFaultError,
  createFault,
  isRetryableDirectoryError,
  isSourceBusyError,
  isSourceChangedError,
  isSourceRevisionChangedError,
  isStaleDirectoryError,
  sourceChangedScope,
  sourceFault,
} from '../../src/transfer/fault'
import { TransferJob } from '../../src/transfer/job'
import type { TransferOutputSession } from '../../src/transfer/output-port'
import { initialReceiveState } from '../../src/transfer/state'
import { mapReceiverFailure } from '../../src/ui/controller/failures'
import { suppressesPreviewOriginalDownload } from '../../src/ui/model'
import { id, mockDiscoveryCatalog, outputFile } from './share-fixture'

const FILE_BYTES = new Uint8Array([1, 2, 3, 4])

function directoryFailureError(
  overrides: Partial<DirectoryFailure> = {},
): DirectoryFailureError {
  const dirId = id(20)
  return new DirectoryFailureError(Object.freeze({
    shareInstance: id(1),
    directoryId: dirId,
    directoryIdText: encodeBase64Url(dirId),
    attemptId: id(30),
    attemptIdText: encodeBase64Url(id(30)),
    code: DIRECTORY_FAILURE_CODE_STALE,
    kind: 'stale',
    retryable: false,
    ...overrides,
  }))
}

function remoteOperationError(
  scope: 'directory' | 'revision' | 'block',
  code: number,
  retryable: boolean,
): RemoteOperationError {
  return new RemoteOperationError(createReceivedProtocolError({
    requestKind: scope === 'directory' ? 'list_children' : 'request_blocks',
    correlation: Object.freeze({
      protocolSessionId: createProtocolSessionIdentity(id(40)),
      protocolOperationId: createProtocolOperationIdentity(41n),
    }),
    content: retryable
      ? { scope, code, retryable: true, retryAfterMilliseconds: 250 }
      : { scope, code, retryable: false },
  }))
}

function remoteRevisionError(code: number, retryable = false): RemoteRevisionError {
  return new RemoteRevisionError(createReceivedProtocolError({
    requestKind: 'open_revisions',
    correlation: Object.freeze({
      protocolSessionId: createProtocolSessionIdentity(id(42)),
      protocolOperationId: createProtocolOperationIdentity(43n),
    }),
    content: retryable
      ? { scope: 'revision', code, retryable: true, retryAfterMilliseconds: 250 }
      : { scope: 'revision', code, retryable: false },
  }))
}

function revisionDescriptor(exactSize: bigint, revSeed: number): FileRevisionDescriptor {
  const shareInstance = id(1)
  const fileId = id(2)
  const fileRevision = id(revSeed)
  return Object.freeze({
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    fileId,
    fileIdText: encodeBase64Url(fileId),
    fileRevision,
    fileRevisionText: encodeBase64Url(fileRevision),
    exactSize,
    geometry: new FileGeometry(exactSize, 1024n),
  })
}

function makeDirectoryTreeFixture(options: Readonly<{
  rootEntries: readonly CatalogEntry[]
  failLoad?: (dirIdText: string) => unknown
  failOpenFile?: (fileIdText: string) => unknown
  emptySubdirId?: Uint8Array<ArrayBuffer>
}>) {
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
  const revisions = Object.freeze({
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
          exactSize: BigInt(FILE_BYTES.byteLength),
          geometry: new FileGeometry(BigInt(FILE_BYTES.byteLength), 1024n),
        }),
        leaseId: id(61),
        release: async () => undefined,
      })
    },
  })
  const broker = Object.freeze({
    readRange: async function* () {
      yield Object.freeze({ offset: 0n, data: FILE_BYTES })
    },
  })
  return { descriptor, catalog, revisions, broker }
}

function makeOutputSession(overrides: Partial<TransferOutputSession> = {}): TransferOutputSession {
  return {
    sessionId: 'source-changed-test',
    capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
    openFile: async () => outputFile({}),
    ...overrides,
  }
}

describe('unified source-changed error classification', () => {
  it('classifies permanent stale directory errors across DirectoryFailureError and RemoteOperationError', () => {
    const staleRecord = directoryFailureError()
    const staleOperation = remoteOperationError('directory', DIRECTORY_FAILURE_CODE_STALE, false)

    for (const error of [staleRecord, staleOperation]) {
      expect(isStaleDirectoryError(error)).toBe(true)
      expect(sourceChangedScope(error)).toBe('directory')
      expect(isSourceChangedError(error)).toBe(true)
      expect(isSourceRevisionChangedError(error)).toBe(false)
      expect(isRetryableDirectoryError(error)).toBe(false)
      expect(mapReceiverFailure(error, () => 'fallback')).toEqual({ kind: 'source-changed', scope: 'directory' })
    }

    const retryableStaleRecord = directoryFailureError({ retryable: true, retryAfterMilliseconds: 250 })
    const retryableStaleOp = remoteOperationError('directory', DIRECTORY_FAILURE_CODE_STALE, true)
    expect(isRetryableDirectoryError(retryableStaleRecord)).toBe(true)
    expect(isRetryableDirectoryError(retryableStaleOp)).toBe(true)

    const nonStaleDirectoryErrors: unknown[] = [
      retryableStaleRecord,
      directoryFailureError({ code: DIRECTORY_FAILURE_CODE_PERMISSION, kind: 'permission' }),
      directoryFailureError({ code: DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT, kind: 'resource-limit' }),
      directoryFailureError({ code: DIRECTORY_FAILURE_CODE_PERMANENT, kind: 'permanent' }),
      retryableStaleOp,
      remoteOperationError('directory', DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT, false),
    ]
    for (const error of nonStaleDirectoryErrors) {
      expect(isStaleDirectoryError(error)).toBe(false)
      expect(sourceChangedScope(error)).toBeUndefined()
      expect(isSourceChangedError(error)).toBe(false)
    }
  })

  it('classifies permanent revision drift errors while rejecting retryable, busy, non-source, and generic preview errors', () => {
    const sourceChangedRevisions: unknown[] = [
      new TransferFaultError(sourceFault(FaultScope.FileLocal, SourceFaultCode.RevisionChanged), 'changed'),
      new TransferFaultError(sourceFault(FaultScope.FileLocal, SourceFaultCode.RevisionInvalidated), 'invalidated'),
      new RevisionReopenedDuringRecoveryError(revisionDescriptor(4n, 10), revisionDescriptor(8n, 11)),
      remoteRevisionError(REVISION_CODE_STALE, false),
      remoteRevisionError(REVISION_CODE_NOT_FOUND, false),
      remoteRevisionError(REVISION_CODE_DRIFT, false),
      remoteOperationError('revision', REVISION_CODE_STALE, false),
      remoteOperationError('revision', REVISION_CODE_NOT_FOUND, false),
      remoteOperationError('revision', REVISION_CODE_DRIFT, false),
    ]
    for (const error of sourceChangedRevisions) {
      expect(isSourceRevisionChangedError(error)).toBe(true)
      expect(sourceChangedScope(error)).toBe('file')
      expect(isSourceChangedError(error)).toBe(true)
      expect(isStaleDirectoryError(error)).toBe(false)
      const mapped = mapReceiverFailure(error, () => 'fallback')
      expect(mapped).toEqual({ kind: 'source-changed', scope: 'file' })
      expect(suppressesPreviewOriginalDownload(mapped)).toBe(true)
    }

    // PreviewRevisionChangedError is mapped at the UI failure boundary without coupling transfer to preview.
    const previewChanged = new PreviewRevisionChangedError('Preview revision changed from its catalog size')
    const mappedPreviewChanged = mapReceiverFailure(previewChanged, () => 'fallback')
    expect(mappedPreviewChanged).toEqual({ kind: 'source-changed', scope: 'file' })
    expect(suppressesPreviewOriginalDownload(mappedPreviewChanged)).toBe(true)

    expect(isSourceBusyError(remoteRevisionError(REVISION_CODE_BUSY, false))).toBe(true)
    expect(isSourceBusyError(remoteOperationError('revision', REVISION_CODE_BUSY, false))).toBe(true)
    expect(isSourceBusyError(remoteOperationError('block', REVISION_CODE_BUSY, false))).toBe(false)
    expect(suppressesPreviewOriginalDownload('unsupported preview')).toBe(false)

    const nonSourceChangedErrors: unknown[] = [
      new TransferFaultError(
        createFault(FaultDomain.Output, FaultScope.FileLocal, SourceFaultCode.RevisionChanged),
        'wrong domain',
      ),
      new RevisionReopenedDuringRecoveryError(revisionDescriptor(4n, 10), revisionDescriptor(4n, 11)),
      remoteRevisionError(REVISION_CODE_STALE, true),
      remoteRevisionError(REVISION_CODE_UNREADABLE, false),
      remoteRevisionError(REVISION_CODE_BUSY, false),
      remoteOperationError('revision', REVISION_CODE_DRIFT, true),
      remoteOperationError('revision', REVISION_CODE_BUSY, false),
      remoteOperationError('block', REVISION_CODE_DRIFT, false),
      new PreviewRuntimeError('File is not a supported preview image or MP4 video'),
      new Error('generic failure'),
    ]
    for (const error of nonSourceChangedErrors) {
      expect(isSourceRevisionChangedError(error)).toBe(false)
      expect(sourceChangedScope(error)).toBeUndefined()
      expect(isSourceChangedError(error)).toBe(false)
    }
  })

  it.each([
    ['stale directory', directoryFailureError()],
    ['stale revision', remoteRevisionError(REVISION_CODE_STALE, false)],
  ] as const)('classifies unsettled WorkspaceTask.markFailed(%s) as source-changed', (_label, error) => {
    const workspace = new WorkspaceTask()
    workspace.beginActive({
      taskId: 'task-source-changed',
      shareInstance: encodeBase64Url(id(1)),
      selectionKey: 'sel-1',
      backend: 'opfs',
      isZipArchive: false,
      display: null,
      initialLifecycle: initialReceiveState('task-source-changed'),
    })
    workspace.markFailed(error)
    expect(workspace.lifecycle).toMatchObject({ kind: 'failed', reason: 'source-changed' })
  })
})

describe('TransferJob stale directory boundaries', () => {
  const selection = new SelectionPolicy(true).snapshot()

  it('settles stale directory with a completed sibling as partial on resumable output and source-changed on portable output', async () => {
    const staleDirId = id(20)
    const staleDirText = encodeBase64Url(staleDirId)
    const fileId = id(21)
    const fixture = makeDirectoryTreeFixture({
      rootEntries: [
        Object.freeze({ kind: 'file', id: fileId, idText: encodeBase64Url(fileId), name: 'keep.txt', expectedSize: 4n }),
        Object.freeze({ kind: 'directory', id: staleDirId, idText: staleDirText, name: 'Removed' }),
      ],
      failLoad: dirIdText => (dirIdText === staleDirText ? directoryFailureError() : undefined),
    })

    const resumableResult = await new TransferJob({
      ...fixture,
      selection,
      output: makeOutputSession({
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
      }),
    }).run()
    expect(resumableResult.status).toBe('partial')
    if (resumableResult.status !== 'partial') throw new Error('expected partial result')
    expect(resumableResult.partialReason).toBe('failures')
    expect(resumableResult.completedFiles).toBe(1n)
    expect(resumableResult.failedDirectories).toBe(1n)

    const portableResult = await new TransferJob({
      ...fixture,
      selection,
      output: makeOutputSession({
        capabilities: { maxConcurrentFiles: 1, resumable: false, partialOutput: false },
      }),
    }).run()
    expect(portableResult.status).toBe('source-changed')
    expect(portableResult.failedDirectories).toBe(1n)
  })

  it('never promotes local output ensureDirectory errors or mixed stale-directory + non-drift file failures to source-changed', async () => {
    const dirId = id(20)
    const dirText = encodeBase64Url(dirId)
    const outputFailFixture = makeDirectoryTreeFixture({
      rootEntries: [Object.freeze({ kind: 'directory', id: dirId, idText: dirText, name: 'EmptyDir' })],
      emptySubdirId: dirId,
    })

    const outputFailureResult = await new TransferJob({
      ...outputFailFixture,
      selection,
      output: makeOutputSession({
        ensureDirectory: async () => { throw directoryFailureError() },
      }),
    }).run()
    expect(outputFailureResult.status).toBe('failed')
    expect(outputFailureResult.failedDirectories).toBe(1n)

    // Mixed stale directory + non-drift file failure must stay generic failed so the
    // non-drift failure (e.g. unreadable/busy/local conflict) is never masked.
    const unreadableFileId = id(22)
    const unreadableFileText = encodeBase64Url(unreadableFileId)
    const mixedFixture = makeDirectoryTreeFixture({
      rootEntries: [
        Object.freeze({ kind: 'directory', id: dirId, idText: dirText, name: 'StaleDir' }),
        Object.freeze({ kind: 'file', id: unreadableFileId, idText: unreadableFileText, name: 'locked.txt', expectedSize: 4n }),
      ],
      failLoad: dirIdText => (dirIdText === dirText ? directoryFailureError() : undefined),
      failOpenFile: fileIdText => (fileIdText === unreadableFileText ? remoteRevisionError(REVISION_CODE_UNREADABLE, false) : undefined),
    })

    const mixedResult = await new TransferJob({
      ...mixedFixture,
      selection,
      output: makeOutputSession(),
    }).run()
    expect(mixedResult.status).toBe('failed')
    expect(mixedResult.failedDirectories).toBe(1n)
    expect(mixedResult.failedFiles).toBe(1n)
  })
})
