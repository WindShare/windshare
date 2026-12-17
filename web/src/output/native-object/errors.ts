import {
  FaultScope,
  OutputFaultCode,
  TransferFaultError,
  isQuotaExceededError,
  outputFault,
} from '../../transfer/fault'

/** No writer was returned, so initialization can be retried without replaying writes. */
export class NativeOutputInitializationError extends TransferFaultError {
  constructor(cause: unknown) {
    const quotaExceeded = isQuotaExceededError(cause)
    super(
      outputFault(
        FaultScope.Job,
        quotaExceeded ? OutputFaultCode.QuotaExceeded : OutputFaultCode.StorageUnavailable,
      ),
      quotaExceeded ? 'Browser storage is full' : 'Browser output could not be initialized',
      { cause },
    )
    this.name = 'NativeOutputInitializationError'
  }
}
