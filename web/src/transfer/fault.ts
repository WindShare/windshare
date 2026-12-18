import { CatalogPageStoreError } from '../catalog/page-store'
import { DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT } from '../protocol/operation-codes'
import { RevisionEvidenceUnavailableError } from '../content/revision-comparison'
import {
  isPermanentDirectoryError,
  isRemoteRevisionUnavailableError,
  isRemoteSourceRevisionChangedError,
  isRetryableDirectoryError,
  isSourceBusyError,
  isStaleDirectoryError,
} from '../content/remote-errors'
import { isRelayAccessDenied, recoveryDecision } from '../receiver/recovery-failure'
import { checkpointDecision, type CheckpointDecision, type CheckpointScopes } from './recovery-scope'
import {
  DOM_ERROR_CLASSES,
  isQuotaExceededErrorName,
  type NativeErrorClass,
} from './native-error'
import type { CatalogCapacityReason, ReceivePauseReason } from './state'

export type { NativeErrorClass } from './native-error'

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
  return error instanceof TransferFaultError &&
    error.fault.domain === FaultDomain.Output &&
    error.fault.code === OutputFaultCode.PortableLimitExceeded
}

export function isQuotaExceededError(error: unknown): boolean {
  if (
    error instanceof TransferFaultError &&
    error.fault.domain === FaultDomain.Output &&
    error.fault.code === OutputFaultCode.QuotaExceeded
  ) {
    return true
  }
  if (error instanceof DOMException || error instanceof Error) {
    return isQuotaExceededErrorName(error.name)
  }
  return false
}

/**
 * Identifies missing or revoked folder/storage authorization (`NotAllowedError`
 * or an explicit `PermissionDenied` output fault). Path-scoped browser write-policy
 * refusals throw `SecurityError` and cannot be resolved by re-granting folder
 * permission, so they stay local write failures rather than pausing the job.
 */
export function isPermissionDeniedError(error: unknown): boolean {
  if (
    error instanceof TransferFaultError &&
    error.fault.domain === FaultDomain.Output &&
    error.fault.code === OutputFaultCode.PermissionDenied
  ) {
    return true
  }
  return error instanceof DOMException && error.name === 'NotAllowedError'
}

export function storagePauseReason(error: unknown): 'storage-full' | 'permission-needed' | undefined {
  if (isQuotaExceededError(error)) return 'storage-full'
  if (isPermissionDeniedError(error)) return 'permission-needed'
  return undefined
}

export { isRetryableDirectoryError, isSourceBusyError, isStaleDirectoryError }

export function isRevisionUnavailableError(error: unknown): boolean {
  return error instanceof RevisionEvidenceUnavailableError || isRemoteRevisionUnavailableError(error)
}

export type SourceChangeScope = 'directory' | 'file'

/**
 * Identifies permanent file-revision source drift across local fault wrapping,
 * recovery reopens, and authenticated revision/block protocol rejections.
 */
export function isSourceRevisionChangedError(error: unknown): boolean {
  if (error instanceof TransferFaultError) {
    return error.fault.domain === FaultDomain.Source && (
      error.fault.code === SourceFaultCode.RevisionChanged ||
      error.fault.code === SourceFaultCode.RevisionInvalidated
    )
  }
  return isRemoteSourceRevisionChangedError(error)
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

export type InterruptedOutput =
  | CheckpointDecision
  | { readonly action: 'retain'; readonly reason: 'transient' | 'refused' | 'share-replaced' }
  | { readonly action: 'empty'; readonly reason: 'refused' }

/** Only a refusal requires checking active writers and durable ranges. A
 * transient loss can resume discovery even before the first byte arrives. */
export function interruptedOutput(
  error: unknown, hasProgress: () => boolean, scopes?: CheckpointScopes,
): InterruptedOutput | undefined {
  const decision = recoveryDecision(error)
  switch (decision.kind) {
    case 'ended':
      // A conflicting descriptor ends this session but cannot authorize deletion of the original share's bytes.
      return decision.evidence === 'share-replaced'
        ? { action: 'retain', reason: decision.evidence }
        : checkpointDecision(decision.evidence, scopes)
    case 'refused': return { action: hasProgress() ? 'retain' : 'empty', reason: 'refused' }
    case 'retry': return { action: 'retain', reason: 'transient' }
    default: return undefined
  }
}

const MAX_NATIVE_CAUSE_DEPTH = 8

export function classifyNativeError(error: unknown): NativeErrorClass {
  let current: unknown = error
  for (let depth = 0; depth < MAX_NATIVE_CAUSE_DEPTH; depth++) {
    if (!(current instanceof DOMException || current instanceof Error)) return 'unclassified'
    const direct = DOM_ERROR_CLASSES[current.name]
    if (direct !== undefined) return direct
    // Unwrap wrapped domain faults so trace logs retain the underlying native exception class.
    if (!(current instanceof TransferFaultError) || current.cause === undefined) return 'unclassified'
    current = current.cause
  }
  return 'unclassified'
}
