import { describe, expect, it } from 'vitest'
import { WorkspaceTask } from '../../src/application/receive/execution-state'
import { DirectoryFailureError } from '../../src/catalog/client'
import {
  DIRECTORY_FAILURE_CODE_PERMANENT,
  DIRECTORY_FAILURE_CODE_PERMISSION,
  DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT,
  DIRECTORY_FAILURE_CODE_STALE,
  type DirectoryFailure,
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
  OutputFaultCode,
  SourceFaultCode,
  TransferFaultError,
  createFault,
  isPermissionDeniedError,
  isPortableLimitExceededError,
  isQuotaExceededError,
  isRetryableDirectoryError,
  isSourceBusyError,
  isSourceChangedError,
  isSourceRevisionChangedError,
  isStaleDirectoryError,
  outputFault,
  sourceChangedScope,
  sourceFault,
} from '../../src/transfer/fault'
import { TransferJob } from '../../src/transfer/job'
import type { TransferOutputSession } from '../../src/transfer/output-port'
import { initialReceiveState } from '../../src/transfer/state'
import { mapReceiverFailure } from '../../src/ui/controller/failures'
import { suppressesPreviewOriginalDownload } from '../../src/ui/model'
import { id, makeDirectoryTreeFixture, outputFile } from './share-fixture'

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

  it('enforces FaultDomain.Output on output fault classifiers', () => {
    expect(isPortableLimitExceededError(
      new TransferFaultError(outputFault(FaultScope.Job, OutputFaultCode.PortableLimitExceeded), 'cap'),
    )).toBe(true)
    expect(isPortableLimitExceededError(
      new TransferFaultError(createFault(FaultDomain.Source, FaultScope.Job, OutputFaultCode.PortableLimitExceeded), 'wrong'),
    )).toBe(false)
    expect(isQuotaExceededError(
      new TransferFaultError(outputFault(FaultScope.FileLocal, OutputFaultCode.QuotaExceeded), 'quota'),
    )).toBe(true)
    expect(isQuotaExceededError(
      new TransferFaultError(createFault(FaultDomain.Source, FaultScope.FileLocal, OutputFaultCode.QuotaExceeded), 'wrong'),
    )).toBe(false)
    expect(isPermissionDeniedError(
      new TransferFaultError(outputFault(FaultScope.FileLocal, OutputFaultCode.PermissionDenied), 'perm'),
    )).toBe(true)
    expect(isPermissionDeniedError(
      new TransferFaultError(createFault(FaultDomain.Source, FaultScope.FileLocal, OutputFaultCode.PermissionDenied), 'wrong'),
    )).toBe(false)
  })

  it.each([
    ['stale directory', directoryFailureError(), 'source-changed'],
    ['stale revision', remoteRevisionError(REVISION_CODE_STALE, false), 'source-changed'],
    ['busy revision', remoteRevisionError(REVISION_CODE_BUSY, false), 'source-busy'],
  ] as const)('classifies unsettled WorkspaceTask.markFailed(%s) as %s', (_label, error, expectedReason) => {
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
    expect(workspace.lifecycle).toMatchObject({ kind: 'failed', reason: expectedReason })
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

    const outputFailureJob = new TransferJob({
      ...outputFailFixture,
      selection,
      output: makeOutputSession({
        ensureDirectory: async () => { throw directoryFailureError() },
      }),
    })
    const outputFailureResult = await outputFailureJob.run()
    expect(outputFailureResult.status).toBe('failed')
    expect(outputFailureResult.failedDirectories).toBe(1n)
    expect(outputFailureResult.discoveryComplete).toBe(true)
    expect(outputFailureJob.progress().discovery).toBe('complete')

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

    // Mixed changed file + permission-denied directory stays generic failed,
    // while pure changed file + stale directory settles as source-changed.
    const changedFileId = id(23)
    const changedFileText = encodeBase64Url(changedFileId)
    const mixedFileAndPermDir = makeDirectoryTreeFixture({
      rootEntries: [
        Object.freeze({ kind: 'file', id: changedFileId, idText: changedFileText, name: 'edited.txt', expectedSize: 4n }),
        Object.freeze({ kind: 'directory', id: dirId, idText: dirText, name: 'Restricted' }),
      ],
      failLoad: dirIdText => (
        dirIdText === dirText
          ? directoryFailureError({ code: DIRECTORY_FAILURE_CODE_PERMISSION, kind: 'permission' })
          : undefined
      ),
      failOpenFile: fileIdText => (fileIdText === changedFileText ? remoteRevisionError(REVISION_CODE_STALE, false) : undefined),
    })
    const mixedFilePermResult = await new TransferJob({
      ...mixedFileAndPermDir,
      selection,
      output: makeOutputSession(),
    }).run()
    expect(mixedFilePermResult.status).toBe('failed')
    expect(mixedFilePermResult.failedFiles).toBe(1n)
    expect(mixedFilePermResult.failedDirectories).toBe(1n)

    const pureDriftMixedKind = makeDirectoryTreeFixture({
      rootEntries: [
        Object.freeze({ kind: 'file', id: changedFileId, idText: changedFileText, name: 'edited.txt', expectedSize: 4n }),
        Object.freeze({ kind: 'directory', id: dirId, idText: dirText, name: 'Removed' }),
      ],
      failLoad: dirIdText => (dirIdText === dirText ? directoryFailureError() : undefined),
      failOpenFile: fileIdText => (fileIdText === changedFileText ? remoteRevisionError(REVISION_CODE_STALE, false) : undefined),
    })
    const pureDriftResult = await new TransferJob({
      ...pureDriftMixedKind,
      selection,
      output: makeOutputSession(),
    }).run()
    expect(pureDriftResult.status).toBe('source-changed')
    expect(pureDriftResult.failedFiles).toBe(1n)
    expect(pureDriftResult.failedDirectories).toBe(1n)
  })
})
