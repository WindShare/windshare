import { DirectoryFailureError } from '../catalog/client'
import { CatalogPageStoreError } from '../catalog/page-store'
import {
  DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT,
  DIRECTORY_FAILURE_CODE_STALE,
  type DirectoryFailureKind,
} from '../catalog/records'
import { BlockLaneAttemptsError } from '../content/broker'
import {
  REVISION_CODE_BUSY,
  REVISION_CODE_DRIFT,
  REVISION_CODE_NOT_FOUND,
  REVISION_CODE_STALE,
} from '../content/flow'
import { RemoteOperationError } from '../content/session-operations'
import {
  RemoteRevisionError,
  RevisionCapacityBusyError,
  RevisionReopenedDuringRecoveryError,
  requiresRevisionLeaseReplacement,
} from '../content/session-services'
import { BandwidthWaitError } from '../contracts/capacity'
import { GenerationRecoveryExhaustedError } from '../receiver/generation-recovery'
import {
  isRelayAccessDenied,
  RelayCooldownError,
  isTerminalRecoveryFailure,
} from '../receiver/recovery-failure'
import { RelayEndpointFailure } from '../receiver/relay-selection/race'
import { LaneAdmissionTransportError } from '../session/lane-admission'
import { OperationRetryError, SessionHandshakeTimeoutError, SessionRuntimeError } from '../session/runtime-types'
import { RelayHeartbeatError } from '../transport/relay/heartbeat'
import { RelayReceiverError } from '../transport/relay/receiver'
import {
  WebRTCChannelClosedError,
  WebRTCRemoteClosedError,
  WebRTCTransportError,
} from '../transport/webrtc/errors'
import type { CatalogCapacityReason, ReceivePauseReason } from './state'

export const FaultDomain = Object.freeze({
  Protocol: 'protocol',
  Source: 'source',
  Output: 'output',
  Checkpoint: 'checkpoint',
  Cancellation: 'cancellation',
} as const)

export type FaultDomain = (typeof FaultDomain)[keyof typeof FaultDomain]

export const FaultScope = Object.freeze({
  Job: 'job',
  DirectoryLocal: 'directory-local',
  FileLocal: 'file-local',
} as const)

export type FaultScope = (typeof FaultScope)[keyof typeof FaultScope]

export const OutputFaultCode = Object.freeze({
  WriteFailed: 'write-failed',
  CommitFailed: 'commit-failed',
  QuotaExceeded: 'quota-exceeded',
  PortableLimitExceeded: 'portable-limit-exceeded',
  PermissionDenied: 'permission-denied',
  DirectoryMetadata: 'directory-metadata',
  StorageUnavailable: 'storage-unavailable',
  TargetCollision: 'target-collision',
} as const)

export type OutputFaultCode = (typeof OutputFaultCode)[keyof typeof OutputFaultCode]

export const SourceFaultCode = Object.freeze({
  RevisionChanged: 'revision-changed',
  RevisionInvalidated: 'revision-invalidated',
  Unavailable: 'unavailable',
  Permanent: 'permanent',
} as const)

export type SourceFaultCode = (typeof SourceFaultCode)[keyof typeof SourceFaultCode]

export const CheckpointFaultCode = Object.freeze({
  Invalid: 'invalid',
  StorageFailed: 'storage-failed',
  Busy: 'busy',
} as const)

export type CheckpointFaultCode = (typeof CheckpointFaultCode)[keyof typeof CheckpointFaultCode]

export type FaultCode = OutputFaultCode | SourceFaultCode | CheckpointFaultCode | string

export interface Fault {
  readonly domain: FaultDomain
  readonly scope: FaultScope
  readonly code: FaultCode
}

const VALID_DOMAINS = new Set<string>(Object.values(FaultDomain))
const VALID_SCOPES = new Set<string>(Object.values(FaultScope))

export function createFault(domain: FaultDomain, scope: FaultScope, code: FaultCode): Fault {
  return Object.freeze({ domain, scope, code })
}

export function outputFault(scope: FaultScope, code: OutputFaultCode): Fault {
  return createFault(FaultDomain.Output, scope, code)
}

export function sourceFault(scope: FaultScope, code: SourceFaultCode): Fault {
  return createFault(FaultDomain.Source, scope, code)
}

export function isFault(value: unknown): value is Fault {
  if (typeof value !== 'object' || value === null) return false
  const record = value as Partial<Fault>
  return typeof record.domain === 'string' && VALID_DOMAINS.has(record.domain) &&
    typeof record.scope === 'string' && VALID_SCOPES.has(record.scope) &&
    typeof record.code === 'string' && record.code.length > 0
}

export class TransferFaultError extends Error {
  readonly fault: Fault

  constructor(fault: Fault, message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'TransferFaultError'
    this.fault = fault
  }
}

/** The failed initial commit left no bytes or file reservation. Replaying the whole file is safe. */
export class RetryableFilePublishError extends TransferFaultError {
  constructor(cause: unknown) {
    super(outputFault(FaultScope.FileLocal, OutputFaultCode.CommitFailed),
      cause instanceof Error ? cause.message : String(cause), { cause })
    this.name = 'RetryableFilePublishError'
  }
}

export class FileDestinationConflictError extends TransferFaultError {
  readonly destinationPath: string

  constructor(destinationPath: string, options?: ErrorOptions) {
    super(outputFault(FaultScope.FileLocal, OutputFaultCode.TargetCollision),
      `WindShare could not verify "${destinationPath}". Check the file in your folder and move it aside before downloading it again.`, options)
    this.name = 'FileDestinationConflictError'
    this.destinationPath = destinationPath
  }
}

/** A failed shared object invalidates every member, while an independent writer owns its failure. */
export function outputFailure(scope: FaultScope, cause: unknown, fallback: OutputFaultCode): TransferFaultError {
  if (cause instanceof TransferFaultError && cause.fault.scope === scope) return cause
  let code: FaultCode = fallback
  if (isQuotaExceededError(cause)) code = OutputFaultCode.QuotaExceeded
  else if (isPermissionDeniedError(cause)) code = OutputFaultCode.PermissionDenied
  else if (cause instanceof TransferFaultError) code = cause.fault.code
  return new TransferFaultError(createFault(FaultDomain.Output, scope, code),
    cause instanceof Error ? cause.message : String(cause), { cause })
}

export class TransferPauseError extends Error {
  readonly reason: ReceivePauseReason

  constructor(reason: ReceivePauseReason, message = 'Transfer paused') {
    super(message)
    this.name = 'TransferPauseError'
    this.reason = reason
  }
}

export class TransferStopError extends Error {
  constructor(message = 'Transfer stopped') {
    super(message)
    this.name = 'TransferStopError'
  }
}

export function isAbortError(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'AbortError'
}

const PORTABLE_LIMIT_MEBIBYTE = 1024n * 1024n

/** Portable downloads have no resume or partial export, so exceeding their cap aborts the whole job. */
export function portableLimitExceededError(maxBytes: bigint): TransferFaultError {
  const limitLabel = maxBytes >= PORTABLE_LIMIT_MEBIBYTE && maxBytes % PORTABLE_LIMIT_MEBIBYTE === 0n
    ? `${Number(maxBytes / PORTABLE_LIMIT_MEBIBYTE)} MiB`
    : `${maxBytes.toString()} bytes`
  return new TransferFaultError(
    outputFault(FaultScope.Job, OutputFaultCode.PortableLimitExceeded),
    `Portable browser download is limited to ${limitLabel}`,
  )
}

export function isPortableLimitExceededError(error: unknown): boolean {
  return error instanceof TransferFaultError && error.fault.code === OutputFaultCode.PortableLimitExceeded
}

export function isQuotaExceededError(error: unknown): boolean {
  if (error instanceof TransferFaultError && error.fault.code === OutputFaultCode.QuotaExceeded) return true
  if (error instanceof DOMException) {
    return error.name === 'QuotaExceededError' || error.name === 'NS_ERROR_DOM_QUOTA_REACHED'
  }
  return error instanceof Error && error.name === 'QuotaExceededError'
}

/**
 * Identifies missing or revoked folder/storage authorization (`NotAllowedError`
 * or an explicit `PermissionDenied` output fault). Path-scoped browser write-policy
 * refusals throw `SecurityError` and cannot be resolved by re-granting folder
 * permission, so they stay local write failures rather than pausing the job.
 */
export function isPermissionDeniedError(error: unknown): boolean {
  if (error instanceof TransferFaultError && error.fault.code === OutputFaultCode.PermissionDenied) return true
  return error instanceof DOMException && error.name === 'NotAllowedError'
}

export function storagePauseReason(error: unknown): 'storage-full' | 'permission-needed' | undefined {
  if (isQuotaExceededError(error)) return 'storage-full'
  if (isPermissionDeniedError(error)) return 'permission-needed'
  return undefined
}

export type SourceChangeScope = 'directory' | 'file'

function isSourceChangedRevisionCode(code: number): boolean {
  return code === REVISION_CODE_STALE ||
    code === REVISION_CODE_NOT_FOUND ||
    code === REVISION_CODE_DRIFT
}

function isPermanentDirectoryError(
  error: unknown,
  kind: DirectoryFailureKind,
  code: number,
): boolean {
  if (error instanceof DirectoryFailureError) {
    return error.failure.kind === kind && !error.failure.retryable
  }
  if (error instanceof RemoteOperationError) {
    return error.scope === 'directory' && error.code === code && !error.retryable
  }
  return false
}

function matchesRemoteRevisionError(
  error: unknown,
  matchesCode: (code: number) => boolean,
  permanentOnly: boolean,
): boolean {
  if (error instanceof RemoteRevisionError) {
    return (!permanentOnly || !error.failure.retryable) && matchesCode(error.failure.code)
  }
  if (error instanceof RemoteOperationError) {
    return error.scope === 'revision' && (!permanentOnly || !error.retryable) && matchesCode(error.code)
  }
  return false
}

/**
 * Identifies retryable remote directory scan failures across authenticated
 * directory-failure records and directory-scoped operation errors.
 */
export function isRetryableDirectoryError(error: unknown): boolean {
  if (error instanceof DirectoryFailureError) {
    return error.failure.retryable
  }
  return error instanceof RemoteOperationError && error.scope === 'directory' && error.retryable
}

/**
 * Identifies permanent stale-directory discovery failures (`0x2001`) whether
 * delivered as an authenticated directory-failure record or an operation error.
 */
export function isStaleDirectoryError(error: unknown): boolean {
  return isPermanentDirectoryError(error, 'stale', DIRECTORY_FAILURE_CODE_STALE)
}

/**
 * Identifies permanent file-revision source drift across local fault wrapping,
 * recovery reopens, and authenticated revision/block protocol rejections.
 */
export function isSourceRevisionChangedError(error: unknown): boolean {
  if (error instanceof RevisionReopenedDuringRecoveryError) {
    return error.comparison.kind === 'observed-change'
  }
  if (error instanceof TransferFaultError) {
    return error.fault.domain === FaultDomain.Source && (
      error.fault.code === SourceFaultCode.RevisionChanged ||
      error.fault.code === SourceFaultCode.RevisionInvalidated
    )
  }
  return matchesRemoteRevisionError(error, isSourceChangedRevisionCode, true)
}

/**
 * Identifies sender-side busy-lock rejections (`0x3009`) on file revisions.
 */
export function isSourceBusyError(error: unknown): boolean {
  return matchesRemoteRevisionError(error, code => code === REVISION_CODE_BUSY, false)
}

/**
 * Classifies permanent source drift by target scope so UI notices report
 * folder vs. file invalidation from the error itself rather than render context.
 */
export function sourceChangedScope(error: unknown): SourceChangeScope | undefined {
  if (isStaleDirectoryError(error)) return 'directory'
  if (isSourceRevisionChangedError(error)) return 'file'
  return undefined
}

/**
 * Single authoritative predicate for permanent source drift across file
 * revisions and directory scans.
 */
export function isSourceChangedError(error: unknown): boolean {
  return sourceChangedScope(error) !== undefined
}

/**
 * Classifies permanent catalog capacity ceilings by owner so browsing and
 * downloads can give accurate guidance: browser-local cache limits can still
 * succeed via `wind get` or a narrower folder, whereas sender share capacity
 * failures are permanent for the affected directory on this live share.
 */
export function catalogCapacityReason(error: unknown): CatalogCapacityReason | undefined {
  if (error instanceof CatalogPageStoreError && error.kind === 'resource-limit') {
    return 'browser-catalog-limit'
  }
  if (isPermanentDirectoryError(error, 'resource-limit', DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT)) {
    return 'share-catalog-limit'
  }
  return undefined
}

export function transferFailureReason(error: unknown): CatalogCapacityReason | 'relay-access-denied' | 'error' {
  if (isRelayAccessDenied(error)) return 'relay-access-denied'
  return catalogCapacityReason(error) ?? 'error'
}

/**
 * Reports whether the browser catalog cache has provably exhausted its
 * committed capacity so no further directory can fit after rollback.
 */
export function isBrowserCatalogStoreExhausted(error: unknown): boolean {
  return error instanceof CatalogPageStoreError &&
    error.kind === 'resource-limit' &&
    error.storeExhausted
}

const MAX_INTERRUPTION_INSPECTION_DEPTH = 8

/**
 * Classifies transient transport, lane, session-recovery, and exhausted remote
 * revision-budget interruptions (capacity backpressure or lease replacement)
 * that should pause resumable backends rather than aborting saved progress.
 * Permanent share stops, protocol violations, revision drift, and local I/O
 * faults return false so they keep their terminal semantics.
 */
export function isRecoverableTransferInterruption(error: unknown, depth = 0): boolean {
  if (depth >= MAX_INTERRUPTION_INSPECTION_DEPTH) return false
  if (error instanceof BlockLaneAttemptsError) return !isRelayAccessDenied(error)
  if (error instanceof RevisionCapacityBusyError || requiresRevisionLeaseReplacement(error)) return true
  if (error instanceof RelayEndpointFailure) {
    return isRecoverableTransferInterruption(error.cause, depth + 1)
  }
  if (error instanceof AggregateError) {
    return error.errors.length > 0 && error.errors.every(cause => isRecoverableTransferInterruption(cause, depth + 1))
  }
  if (error instanceof RelayReceiverError) return !isTerminalRecoveryFailure(error)
  return isTransientLaneOrTransportError(error)
}

function isTransientLaneOrTransportError(error: unknown): boolean {
  if (error instanceof SessionRuntimeError) return error.scope === 'lane'
  if (error instanceof DOMException && error.name === 'TimeoutError') return true
  return error instanceof BandwidthWaitError ||
    error instanceof OperationRetryError ||
    error instanceof RelayHeartbeatError ||
    error instanceof SessionHandshakeTimeoutError ||
    error instanceof LaneAdmissionTransportError ||
    error instanceof GenerationRecoveryExhaustedError ||
    error instanceof RelayCooldownError ||
    error instanceof WebRTCTransportError ||
    error instanceof WebRTCRemoteClosedError ||
    error instanceof WebRTCChannelClosedError
}

export type NativeErrorClass =
  | 'abort'
  | 'timeout'
  | 'not_allowed'
  | 'not_found'
  | 'invalid_state'
  | 'quota_exceeded'
  | 'data'
  | 'security'
  | 'not_supported'
  | 'no_modification_allowed'
  | 'type_mismatch'
  | 'unknown'

const DOM_ERROR_CLASSES: Readonly<Record<string, NativeErrorClass>> = Object.freeze({
  AbortError: 'abort',
  TimeoutError: 'timeout',
  NotAllowedError: 'not_allowed',
  NotFoundError: 'not_found',
  InvalidStateError: 'invalid_state',
  QuotaExceededError: 'quota_exceeded',
  DataError: 'data',
  SecurityError: 'security',
  NotSupportedError: 'not_supported',
  NoModificationAllowedError: 'no_modification_allowed',
  TypeMismatchError: 'type_mismatch',
})

const MAX_NATIVE_CAUSE_DEPTH = 8

export function classifyNativeError(error: unknown): NativeErrorClass {
  let current: unknown = error
  for (let depth = 0; depth < MAX_NATIVE_CAUSE_DEPTH; depth++) {
    if (!(current instanceof DOMException || current instanceof Error)) return 'unknown'
    const direct = DOM_ERROR_CLASSES[current.name]
    if (direct !== undefined) return direct
    // Unwrap wrapped domain faults so trace logs retain the underlying native exception class.
    if (!(current instanceof TransferFaultError) || current.cause === undefined) return 'unknown'
    current = current.cause
  }
  return 'unknown'
}
