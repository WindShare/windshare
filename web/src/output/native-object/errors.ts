import {
  FaultScope,
  OutputFaultCode,
  TransferFaultError,
  classifyNativeError,
  outputFault,
  type NativeErrorClass,
} from '../../transfer/fault'

const PERMANENT_NATIVE_OUTPUT_INIT_CLASSES: ReadonlySet<NativeErrorClass> = new Set([
  'not_supported',
  'dom_unknown',
  'security',
  'data_clone',
  'invalid_access',
])

/** No writer was returned, so initialization can be retried without replaying writes. */
export class NativeOutputInitializationError extends TransferFaultError {
  constructor(cause: unknown) {
    super(
      outputFault(FaultScope.Job, OutputFaultCode.StorageUnavailable),
      'Browser output could not be initialized',
      { cause },
    )
    this.name = 'NativeOutputInitializationError'
  }
}

export function isPermanentNativeOutputErrorClass(errorClass: NativeErrorClass): boolean {
  return PERMANENT_NATIVE_OUTPUT_INIT_CLASSES.has(errorClass)
}

/**
 * Identifies zero-write initialization failures that prove the browser's OPFS sync
 * backend is unusable in this context, allowing callers to downgrade capabilities
 * and fall back to portable downloads without misclassifying quota or lock faults.
 */
export function isPermanentNativeOutputInitializationError(error: unknown): boolean {
  return error instanceof NativeOutputInitializationError &&
    isPermanentNativeOutputErrorClass(classifyNativeError(error))
}
