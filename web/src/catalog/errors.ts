import type { CatalogPageRequest, DirectoryFailure } from './records'

export interface CatalogScanProgress {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly attemptId: Uint8Array<ArrayBuffer>
  readonly discoveredEntries: bigint
}

export type CatalogScanProgressListener = (progress: CatalogScanProgress) => void

export interface CatalogOperationClient {
  fetchPage(
    request: CatalogPageRequest,
    signal: AbortSignal,
    onProgress?: CatalogScanProgressListener,
  ): Promise<Uint8Array>
  failProtocol?(reason: unknown): Promise<void>
}

export interface CatalogRequestOptions {
  readonly signal?: AbortSignal
  /**
   * Permits bypassing a cached retryable `DirectoryFailureError` once its
   * cooldown elapses. Verified cached pages and active wire flights are always
   * reused under suite-02's immutable single-generation invariant.
   */
  readonly explicitRetry?: boolean
}

export class DirectoryFailureError extends Error {
  readonly failure: DirectoryFailure

  constructor(failure: DirectoryFailure) {
    super(`Directory scan failed with authenticated code 0x${failure.code.toString(16)}`)
    this.name = 'DirectoryFailureError'
    this.failure = failure
  }
}

export class CatalogClientError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'CatalogClientError'
  }
}

export class CatalogProtocolViolation {
  readonly reason: unknown

  constructor(reason: unknown) {
    this.reason = reason
  }
}

export function awaitWithAbort<T>(promise: Promise<T>, signal: AbortSignal | undefined): Promise<T> {
  if (signal === undefined) return promise
  signal.throwIfAborted()
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    signal.addEventListener('abort', abort, { once: true })
    promise.then(
      (value) => {
        signal.removeEventListener('abort', abort)
        resolve(value)
      },
      (error: unknown) => {
        signal.removeEventListener('abort', abort)
        reject(error)
      },
    )
  })
}
