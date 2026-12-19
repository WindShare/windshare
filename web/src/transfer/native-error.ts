/**
 * Zero-dependency DOMException / native storage error taxonomy shared by
 * main-thread fault classification and lightweight Dedicated Worker bundles.
 */
export type NativeErrorClass =
  | 'abort'
  | 'timeout'
  | 'not_allowed'
  | 'not_found'
  | 'invalid_state'
  | 'quota_exceeded'
  | 'data'
  | 'data_clone'
  | 'security'
  | 'not_supported'
  | 'no_modification_allowed'
  | 'type_mismatch'
  | 'operation'
  | 'invalid_access'
  | 'dom_unknown'
  | 'unclassified'

export const DOM_ERROR_CLASSES: Readonly<Record<string, NativeErrorClass>> = Object.freeze({
  AbortError: 'abort',
  TimeoutError: 'timeout',
  NotAllowedError: 'not_allowed',
  NotFoundError: 'not_found',
  InvalidStateError: 'invalid_state',
  QuotaExceededError: 'quota_exceeded',
  NS_ERROR_DOM_QUOTA_REACHED: 'quota_exceeded',
  DataError: 'data',
  DataCloneError: 'data_clone',
  SecurityError: 'security',
  NotSupportedError: 'not_supported',
  NoModificationAllowedError: 'no_modification_allowed',
  TypeMismatchError: 'type_mismatch',
  OperationError: 'operation',
  InvalidAccessError: 'invalid_access',
  UnknownError: 'dom_unknown',
})

const VALID_NATIVE_ERROR_CLASSES: ReadonlySet<string> = new Set<NativeErrorClass>([
  ...Object.values(DOM_ERROR_CLASSES),
  'unclassified',
])

export function isQuotaExceededErrorName(name: unknown): boolean {
  return name === 'QuotaExceededError' || name === 'NS_ERROR_DOM_QUOTA_REACHED'
}

export function isNativeErrorClass(value: unknown): value is NativeErrorClass {
  return typeof value === 'string' && VALID_NATIVE_ERROR_CLASSES.has(value)
}

export function nativeErrorClassForName(name: unknown): NativeErrorClass {
  if (typeof name !== 'string') return 'unclassified'
  return DOM_ERROR_CLASSES[name] ?? 'unclassified'
}
