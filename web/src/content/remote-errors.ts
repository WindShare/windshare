import { DirectoryFailureError } from '../catalog/client'
import type { DirectoryFailureKind } from '../catalog/records'
import {
  DIRECTORY_FAILURE_CODE_STALE,
  REVISION_CODE_BUSY,
  REVISION_CODE_DRIFT,
  REVISION_CODE_NOT_FOUND,
  REVISION_CODE_STALE,
  REVISION_CODE_UNAVAILABLE,
} from '../protocol/operation-codes'
import { RemoteOperationError } from './session-operations'
import {
  RemoteRevisionError,
  RevisionReopenedDuringRecoveryError,
} from './session-services'

/**
 * Maps permanent revision failure codes that indicate the shared file can no
 * longer be served from the current link. Web surfaces `0x3002` (not found) as
 * user-facing source-changed alongside `0x3001`/`0x3007` (whereas Go classifies
 * `ErrRevisionNotFound` as `SourcePermanent`) so browsers guide users to ask
 * for a new link instead of offering futile same-link retries.
 */
function isSourceChangedRevisionCode(code: number): boolean {
  return code === REVISION_CODE_STALE ||
    code === REVISION_CODE_NOT_FOUND ||
    code === REVISION_CODE_DRIFT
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
 * Matches permanent remote directory failures by semantic kind and wire code
 * across both `DirectoryFailureError` records and `RemoteOperationError`.
 */
export function isPermanentDirectoryError(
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

/**
 * Identifies permanent stale-directory discovery failures (`0x2001`) whether
 * delivered as an authenticated directory-failure record or an operation error.
 */
export function isStaleDirectoryError(error: unknown): boolean {
  return isPermanentDirectoryError(error, 'stale', DIRECTORY_FAILURE_CODE_STALE)
}

/**
 * Identifies permanent remote file-revision source drift across recovery
 * reopens and authenticated revision/block protocol rejections.
 */
export function isRemoteSourceRevisionChangedError(error: unknown): boolean {
  if (error instanceof RevisionReopenedDuringRecoveryError) {
    return error.comparison.kind === 'observed-change'
  }
  return matchesRemoteRevisionError(error, isSourceChangedRevisionCode, true)
}

export function isRemoteRevisionUnavailableError(error: unknown): boolean {
  if (error instanceof RevisionReopenedDuringRecoveryError) return error.comparison.kind === 'unavailable'
  return matchesRemoteRevisionError(error, code => code === REVISION_CODE_UNAVAILABLE, false)
}

/**
 * Identifies sender-side busy-lock rejections (`0x3009`) on file revisions.
 */
export function isSourceBusyError(error: unknown): boolean {
  return matchesRemoteRevisionError(error, code => code === REVISION_CODE_BUSY, false)
}
