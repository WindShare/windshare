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
    const code = isQuotaExceededError(cause)
      ? OutputFaultCode.QuotaExceeded
      : OutputFaultCode.StorageUnavailable
    super(
      outputFault(FaultScope.Job, code),
      'Browser output could not be initialized',
      { cause },
    )
    this.name = 'NativeOutputInitializationError'
  }
}
