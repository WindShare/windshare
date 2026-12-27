import { BLOCK_BROKER_PARALLEL_READS, type BlockRangeReader } from '../content/broker'
import { ByteRangeSet, byteRange } from '../content/geometry'
import type { FileRevisionDescriptor } from '../content/records'
import { compareRevisionDescriptors, compareRevisionMetadata, RevisionEvidenceUnavailableError } from '../content/revision-comparison'
import {
  RemoteRevisionError,
  RevisionCapacityBusyError,
  RevisionReopenedDuringRecoveryError,
  requiresRevisionLeaseReplacement,
  type OpenedRevision,
  type RevisionReader,
} from '../content/session-services'
import { encodeBase64Url } from '../crypto/bytes'
import { ActiveFileWrite } from './active-file-write'
import type { DiscoveredFile } from './discovery'
import type { FileAdmission, FilePipeline } from './file-pipeline'
import {
  FaultScope,
  RetryableFilePublishError,
  SourceFaultCode,
  TransferFaultError,
  TransferPauseError,
  TransferStopError,
  isRevisionUnavailableError,
  isSourceBusyError,
  isSourceRevisionChangedError,
  sourceFault,
  storagePauseReason,
} from './fault'
import type { CompletedOutputFile, TransferOutputFile, TransferOutputSession } from './output-port'
import type { ReceivePauseReason } from './state'

const MIN_CAPACITY_RETRY_MS = 100
const MAX_CAPACITY_WAIT_MS = 60_000
const MAX_LEASE_RETRIES = 3
// Allow one reopen readmission without newly written bytes (e.g. a reconnect
// before the first block arrives), then stop if a second consecutive reopen
// still makes zero progress.
const MAX_STALLED_REOPEN_RETRIES = 1

export interface FileTransferContext {
  readonly pipeline: FilePipeline
  readonly revisions: RevisionReader
  readonly broker: BlockRangeReader
  readonly output: TransferOutputSession
  readonly signal: AbortSignal
  readonly getExit: () => TransferExit | undefined
  readonly trackWrite?: (file: ActiveFileWrite | undefined) => void
  readonly onUncheckpointedWrite?: () => void
  readonly pauseForInterruption?: (error: unknown) => boolean
  readonly onOutputFailure?: (error: unknown) => void
  readonly onMemberFailure?: () => void
  readonly onInitialCoverage?: (bytes: bigint) => void
  readonly onObjectBytes?: (bytes: number) => void
  readonly onWriteCoverageChange?: (delta: bigint) => void
  readonly onCapacityWait?: (deltaWaiting: number, addedWaitMs: number, addedAttempt: number) => void
  readonly remainingWork?: () => { readonly bytes: number; readonly known: boolean }
}

export type TransferPause = Readonly<{
  kind: 'paused'
  reason: ReceivePauseReason
  sharedOutputFailure?: TransferFaultError
}>

export type TransferExit =
  | TransferPause
  | Readonly<{ kind: 'stopped' | 'detached' | 'aborted' }>
  | Readonly<{ kind: 'failed'; error: unknown }>

type DeferredSource = Readonly<{ kind: 'source-deferred'; error: unknown }>

export type SingleFileTransferOutcome = TransferExit
  | Readonly<{ kind: 'completed'; size: bigint }>
  | Readonly<{ kind: 'source-changed' }>
  | Readonly<{ kind: 'source-unavailable'; error: unknown }>
  | DeferredSource
  | Readonly<{ kind: 'source-busy'; error: unknown }>

type RevisionReadmission =
  | Readonly<{ kind: 'checkpoint'; revision: FileRevisionDescriptor }>
  | Readonly<{ kind: 'discarded-publication'; revision: FileRevisionDescriptor; failure: RetryableFilePublishError }>

interface FileTransferAttemptState {
  readonly attemptIndex: number
  readonly leaseRetries: number
  readonly stalledReopens: number
  readonly retriedPublication: boolean
  readonly readmission?: RevisionReadmission
}

type AttemptResult =
  | SingleFileTransferOutcome
  | Readonly<{ kind: 'retry'; from: 'checkpoint' | 'restart'; next: FileTransferAttemptState }>

/**
 * Downloads missing byte ranges of one file in parallel, flushing physical writes
 * before committing checkpoints so resumes never rely on unverified metadata.
 */
export async function transferSingleFile(
  ctx: FileTransferContext,
  file: DiscoveredFile,
): Promise<SingleFileTransferOutcome> {
  let state: FileTransferAttemptState = {
    attemptIndex: 0,
    leaseRetries: 0,
    stalledReopens: 0,
    retriedPublication: false,
  }
  const admission = ctx.pipeline.forFile()
  try {
    for (;;) {
      const preflight = ctx.getExit()
      if (preflight !== undefined) return preflight
      if (ctx.signal.aborted) return { kind: 'failed', error: ctx.signal.reason }

      const attempt = await attemptSingleFileTransfer(ctx, file, state, admission)
      if (attempt.kind !== 'retry') return attempt
      ctx.trackWrite?.(undefined)
      admission.retry(attempt.from)
      state = attempt.next
    }
  } finally {
    admission.releaseWindow()
  }
}

async function attemptSingleFileTransfer(
  ctx: FileTransferContext,
  file: DiscoveredFile,
  state: FileTransferAttemptState,
  admission: FileAdmission,
): Promise<AttemptResult> {
  let opened: OpenedRevision | undefined
  let writer: TransferOutputFile | undefined
  let initialBytes = 0n
  let active: ActiveFileWrite | undefined
  let release: Promise<void> | undefined
  try {
    await admission.prepare()
    ctx.signal.throwIfAborted()
    const completed = await checkAlreadyCompleted(ctx, file, state.attemptIndex)
    if (completed !== undefined) {
      ctx.onInitialCoverage?.(completed.size)
      return { kind: 'completed', size: completed.size }
    }

    opened = await openRevisionWithBackoff(ctx, file.entry.id, admission)
    verifyReadmittedRevision(state.readmission, opened.descriptor)

    const desc = opened.descriptor
    const revisionText = encodeBase64Url(desc.fileRevision)
    await admission.beginOutput(desc.geometry)
    ctx.signal.throwIfAborted()
    writer = await openOutputFile(ctx, file, opened, revisionText)

    verifySavedRevision(writer, opened, revisionText)

    active = new ActiveFileWrite(writer, desc.exactSize, ctx.signal, ctx.output.capabilities.periodicCheckpoint)
    ctx.trackWrite?.(active)
    initialBytes = active.coverage
    if (state.attemptIndex === 0 && initialBytes > 0n) ctx.onInitialCoverage?.(initialBytes)

    await streamMissingRanges(ctx, opened, active)
    release = releaseLease(opened).then(() => admission.releaseWindow())
    ctx.onUncheckpointedWrite?.()
    try {
      await active.commit()
    } catch (error) {
      if (!(error instanceof RetryableFilePublishError) || initialBytes !== 0n) throw error
      return retryDiscardedPublication(ctx, active.coverage, desc, state, error)
    }
    return { kind: 'completed', size: desc.exactSize }
  } catch (error) {
    await active?.finishWrites()
    return await handleFileError(ctx, writer, active, initialBytes, active?.failure ?? error, state)
  } finally {
    active?.unlinkCancellation()
    // A shared read can delay lease retirement after the writer is settled.
    admission.finishOutput()
    await (release ?? releaseLease(opened))
  }
}

function retryDiscardedPublication(
  ctx: FileTransferContext,
  discardedBytes: bigint,
  revision: FileRevisionDescriptor,
  state: FileTransferAttemptState,
  error: RetryableFilePublishError,
): AttemptResult {
  // The backend has already removed this attempt's entire output, even if a pending exit or the retry limit wins.
  ctx.trackWrite?.(undefined)
  ctx.onWriteCoverageChange?.(-discardedBytes)
  const exit = ctx.getExit()
  if (exit !== undefined) return exit
  if (ctx.signal.aborted || !ctx.output.capabilities.resumable || state.retriedPublication) {
    ctx.onMemberFailure?.()
    return { kind: 'failed', error }
  }
  return {
    kind: 'retry',
    from: 'restart',
    next: {
      ...state,
      attemptIndex: state.attemptIndex + 1,
      retriedPublication: true,
      readmission: { kind: 'discarded-publication', revision, failure: error },
    },
  }
}

async function releaseLease(opened: OpenedRevision | undefined): Promise<void> {
  try { await opened?.release() } catch { /* Received bytes can be committed independently of the sender. */ }
}

function checkAlreadyCompleted(
  ctx: FileTransferContext,
  file: DiscoveredFile,
  attemptIndex: number,
): Promise<CompletedOutputFile | undefined> {
  // Only check prior completion on the initial attempt; retry attempts are already streaming.
  if (attemptIndex > 0 || ctx.output.checkCompleted === undefined) {
    return Promise.resolve(undefined)
  }
  return ctx.output.checkCompleted(file.entry.idText, ctx.signal)
}

function verifyReadmittedRevision(
  prior: RevisionReadmission | undefined,
  current: FileRevisionDescriptor,
): void {
  if (prior === undefined) return
  const comparison = compareRevisionDescriptors(prior.revision, current)
  if (comparison.kind === 'metadata-agreement') return
  // A failed initial publication already discarded its bytes. There is no
  // checkpoint to pause and no evidence authorizing a replacement writer.
  if (comparison.kind === 'unavailable' && prior.kind === 'discarded-publication') throw prior.failure
  throw new RevisionReopenedDuringRecoveryError(prior.revision, current)
}

function openOutputFile(
  ctx: FileTransferContext,
  file: DiscoveredFile,
  opened: OpenedRevision,
  revisionText: string,
): Promise<TransferOutputFile> {
  const desc = opened.descriptor
  const modifiedTimeMs = desc.modifiedTime === undefined
    ? undefined
    : desc.modifiedTime.seconds * 1_000n + BigInt(Math.floor(desc.modifiedTime.nanoseconds / 1_000_000))
  return ctx.output.openFile({
    fileId: file.entry.idText,
    path: file.relativePath,
    sourcePath: file.sourcePath,
    revision: revisionText,
    ...(desc.sourceMetadata === undefined ? {} : { sourceMetadata: desc.sourceMetadata }),
    exactSize: desc.exactSize,
    ...(modifiedTimeMs === undefined ? {} : { modifiedTimeMilliseconds: modifiedTimeMs }),
  }, ctx.signal)
}

function verifySavedRevision(
  writer: TransferOutputFile,
  opened: OpenedRevision,
  revisionText: string,
): void {
  if (writer.savedRevision === undefined || writer.completedRanges.length === 0) return
  const desc = opened.descriptor
  const comparison = compareRevisionMetadata(
    {
      fileRevision: writer.savedRevision,
      exactSize: writer.savedSize ?? desc.exactSize,
      ...(writer.savedSourceMetadata === undefined ? {} : { sourceMetadata: writer.savedSourceMetadata }),
    },
    {
      fileRevision: revisionText,
      exactSize: desc.exactSize,
      ...(desc.sourceMetadata === undefined ? {} : { sourceMetadata: desc.sourceMetadata }),
    },
  )
  if (comparison.kind === 'unavailable') throw new RevisionEvidenceUnavailableError()
  if (comparison.kind === 'observed-change') {
    throw new TransferFaultError(sourceFault(FaultScope.FileLocal, SourceFaultCode.RevisionChanged), 'Source file changed')
  }
}

async function streamMissingRanges(
  ctx: FileTransferContext,
  opened: OpenedRevision,
  active: ActiveFileWrite,
): Promise<void> {
  const size = opened.descriptor.exactSize
  const missing = active.ranges.missingFrom(new ByteRangeSet(size, [byteRange(0n, size)]))
  for (const span of missing.ranges) {
    active.signal.throwIfAborted()
    const stream = ctx.broker.readRange(opened.descriptor, opened.leaseId, span, {
      signal: active.signal,
      maximumParallel: BLOCK_BROKER_PARALLEL_READS,
      ...(ctx.onObjectBytes === undefined ? {} : { onReceive: ctx.onObjectBytes }),
      ...(ctx.remainingWork === undefined ? {} : { remainingWork: ctx.remainingWork }),
    })
    for await (const slice of stream) {
      active.signal.throwIfAborted()
      if (slice.data.byteLength === 0) continue
      ctx.onUncheckpointedWrite?.()
      await active.write(slice.offset, slice.data, ctx.onWriteCoverageChange)
    }
  }
}

async function openRevisionWithBackoff(
  ctx: FileTransferContext,
  fileId: Uint8Array,
  admission: FileAdmission,
): Promise<OpenedRevision> {
  let waitedMs = 0
  let retriedBusySource = false
  for (;;) {
    ctx.signal.throwIfAborted()
    const ahead = admission.isLookahead
    try {
      return await admission.open(ctx.revisions, fileId, ctx.signal)
    } catch (error) {
      // A lock observed ahead of demand may have cleared by the time this
      // file could actually be written. Never poll a persistently busy source.
      if (ahead && !retriedBusySource && isSourceBusyError(error)) {
        retriedBusySource = true
        await admission.deferUntilNeeded('source-busy')
        continue
      }
      if (!(error instanceof RevisionCapacityBusyError)) throw error
      waitedMs += await waitForSenderCapacity(ctx, admission, error, MAX_CAPACITY_WAIT_MS - waitedMs)
    }
  }
}

async function waitForSenderCapacity(
  ctx: FileTransferContext,
  admission: FileAdmission,
  error: RevisionCapacityBusyError,
  budgetMs: number,
): Promise<number> {
  let remaining = Math.max(MIN_CAPACITY_RETRY_MS, error.retryAfterMilliseconds)
  // Time spent behind other files satisfies Retry-After, but does not
  // represent a sender stall or consume the user's interruption budget.
  if (admission.isLookahead) {
    const start = performance.now()
    await admission.deferUntilNeeded('capacity')
    remaining -= Math.floor(performance.now() - start)
    if (remaining <= 0) return 0
  }
  if (budgetMs <= 0) throw error
  const delayMs = Math.min(remaining, budgetMs)
  ctx.onCapacityWait?.(1, delayMs, 1)
  try {
    await sleepAbortable(delayMs, ctx.signal)
    return delayMs
  } finally {
    ctx.onCapacityWait?.(-1, 0, 0)
  }
}

async function handleFileError(
  ctx: FileTransferContext,
  writer: TransferOutputFile | undefined,
  active: ActiveFileWrite | undefined,
  initialBytes: bigint,
  error: unknown,
  state: FileTransferAttemptState,
): Promise<AttemptResult> {
  const exit = ctx.getExit()
  if (exit !== undefined && exit.kind !== 'paused') return abortFile(ctx, writer, error, exit)
  if (error instanceof TransferStopError) return abortFile(ctx, writer, error, { kind: 'stopped' })
  if (isSourceRevisionChangedError(error)) return abortFile(ctx, writer, error, { kind: 'source-changed' })
  if (exit?.sharedOutputFailure !== undefined) return abortFile(ctx, writer, exit.sharedOutputFailure, exit)
  if (active?.failure !== undefined || error instanceof TransferFaultError || storagePauseReason(error) !== undefined) {
    return abortFile(ctx, writer, error, outputFailureOutcome(ctx, error))
  }

  const pauseReason = exit?.reason ?? (error instanceof TransferPauseError ? error.reason : undefined)
  if (pauseReason !== undefined) return pauseFile(ctx, writer, active, error, { kind: 'paused', reason: pauseReason })
  if (isRevisionUnavailableError(error)) return settleUnverifiedRevision(ctx, writer, active, error)
  const next = nextRetryStateFor(ctx, (active?.coverage ?? 0n) > initialBytes, error, state)
  if (next !== undefined) {
    try {
      await active?.checkpointForRetry()
      return { kind: 'retry', from: active?.hasProgress ? 'checkpoint' : 'restart', next }
    } catch (cause) {
      return abortFile(ctx, writer, cause, outputFailureOutcome(ctx, cause))
    }
  }
  if (ctx.pauseForInterruption?.(error)) {
    return pauseFile(ctx, writer, active, error, { kind: 'paused', reason: 'interrupted' })
  }
  return abortFile(ctx, writer, error, terminalFileOutcome(error))
}

function settleUnverifiedRevision(
  ctx: FileTransferContext,
  writer: TransferOutputFile | undefined,
  active: ActiveFileWrite | undefined,
  error: unknown,
): Promise<SingleFileTransferOutcome> {
  if (ctx.output.capabilities.resumable) {
    return pauseFile(ctx, writer, active, error, { kind: 'source-deferred', error })
  }
  return abortFile(ctx, writer, error, { kind: 'source-unavailable', error })
}

function terminalFileOutcome(error: unknown): SingleFileTransferOutcome {
  if (isSourceBusyError(error)) return { kind: 'source-busy', error }
  if (error instanceof RemoteRevisionError && !(error instanceof RevisionCapacityBusyError)) {
    return { kind: 'source-unavailable', error }
  }
  return { kind: 'failed', error }
}

/** A storage failure retires its writer. Healthy siblings can still save their own ranges when the job pauses. */
function outputFailureOutcome(ctx: FileTransferContext, error: unknown): TransferExit {
  const exit = ctx.getExit()
  if (exit !== undefined && exit.kind !== 'paused') return exit
  ctx.onOutputFailure?.(error)
  const reason = storagePauseReason(error)
  return ctx.output.capabilities.resumable && reason !== undefined ? { kind: 'paused', reason } : { kind: 'failed', error }
}

export function isMemberFailureOutcome(outcome: SingleFileTransferOutcome): boolean {
  return outcome.kind === 'source-changed' ||
    outcome.kind === 'source-unavailable' ||
    outcome.kind === 'source-busy' ||
    outcome.kind === 'failed'
}

async function abortFile(
  ctx: FileTransferContext,
  writer: TransferOutputFile | undefined,
  cause: unknown,
  outcome: SingleFileTransferOutcome,
): Promise<SingleFileTransferOutcome> {
  // Notify the job before aborting the writer or awaiting lease release so all-or-nothing
  // outputs cannot race sibling discovery/directory calls against a newly tainted writer.
  if (isMemberFailureOutcome(outcome)) ctx.onMemberFailure?.()
  try { await writer?.abort(cause) } catch { /* Cleanup cannot replace the cause that retired this writer. */ }
  return outcome
}

async function pauseFile(
  ctx: FileTransferContext,
  writer: TransferOutputFile | undefined,
  active: ActiveFileWrite | undefined,
  error: unknown,
  outcome: TransferPause | DeferredSource,
): Promise<SingleFileTransferOutcome> {
  if (active === undefined) return abortFile(ctx, writer, error, outcome)
  try {
    await active.pause(error)
    return outcome
  } catch (cause) {
    return abortFile(ctx, writer, cause, outputFailureOutcome(ctx, cause))
  }
}

function nextRetryStateFor(
  ctx: FileTransferContext,
  madeProgress: boolean,
  error: unknown,
  state: FileTransferAttemptState,
): FileTransferAttemptState | undefined {
  if (!ctx.output.capabilities.resumable || ctx.signal.aborted) return undefined
  if (isReusableReopenedRevisionError(error)) {
    const stalledReopens = madeProgress ? 0 : state.stalledReopens + 1
    if (stalledReopens > MAX_STALLED_REOPEN_RETRIES) return undefined
    return {
      ...state,
      attemptIndex: state.attemptIndex + 1,
      leaseRetries: madeProgress ? 0 : state.leaseRetries,
      stalledReopens,
      readmission: { kind: 'checkpoint', revision: error.previous },
    }
  }
  if (requiresRevisionLeaseReplacement(error)) {
    const leaseRetries = madeProgress ? 0 : state.leaseRetries + 1
    if (leaseRetries > MAX_LEASE_RETRIES) return undefined
    return {
      ...state,
      attemptIndex: state.attemptIndex + 1,
      leaseRetries,
      stalledReopens: madeProgress ? 0 : state.stalledReopens,
    }
  }
  return undefined
}

function isReusableReopenedRevisionError(error: unknown): error is RevisionReopenedDuringRecoveryError {
  return error instanceof RevisionReopenedDuringRecoveryError &&
    error.comparison.kind === 'metadata-agreement'
}

function sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(signal.reason); return }
    const onAbort = () => { clearTimeout(timer); reject(signal.reason) }
    const timer = setTimeout(() => { signal.removeEventListener('abort', onAbort); resolve() }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}
