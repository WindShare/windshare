import { classifyNativeError, type NativeErrorClass } from '../../transfer/fault'
import { emitOutputTrace, type OutputTraceSource } from '../diagnostics'

export interface DirectoryPickerWindow {
  readonly showDirectoryPicker?: (options?: { mode?: 'read' | 'readwrite' }) => Promise<FileSystemDirectoryHandle>
}

// Timing alone cannot distinguish a host dismissal from a user's cancellation.
export const IMMEDIATE_PICKER_ABORT_MS = 100

const ANDROID_WEBVIEW_UA = /\bAndroid\b.*(?:;\s*wv\b|\bVia\/)/i
const ANDROID_WEBVIEW_BRAND = 'Android WebView'

export interface DirectoryPickerNavigator {
  readonly userAgent?: string
  readonly userAgentData?: { readonly brands?: readonly { readonly brand: string }[] }
}

export function hasUnverifiedDirectoryPicker(browser?: DirectoryPickerNavigator): boolean {
  // WebView delegates folder selection to its host, which can replace the UA with Chrome's.
  // Either signal warrants a working alternative until the picker returns a handle.
  return ANDROID_WEBVIEW_UA.test(browser?.userAgent ?? '') ||
    browser?.userAgentData?.brands?.some(({ brand }) => brand === ANDROID_WEBVIEW_BRAND) === true
}

export type DirectoryPickerRejectionReason = 'abort' | 'immediate-abort' | 'unsupported' | 'other'

export interface DirectoryPickerRejection {
  readonly kind: 'rejected'
  readonly error: unknown
  readonly reason: DirectoryPickerRejectionReason
  readonly rejectedAt: number
}

export type DirectoryPickerResult =
  | Readonly<{ kind: 'selected'; handle: FileSystemDirectoryHandle }>
  | DirectoryPickerRejection

export interface StartDirectoryPickerOptions {
  readonly windowPort: DirectoryPickerWindow
  readonly choiceId: string
  readonly attempt: number
  readonly trace?: OutputTraceSource
  readonly now?: () => number
}

function classifyRejection(errorClass: NativeErrorClass, elapsed: number): DirectoryPickerRejectionReason {
  if (errorClass === 'abort') return elapsed < IMMEDIATE_PICKER_ABORT_MS ? 'immediate-abort' : 'abort'
  if (errorClass === 'not_supported') return 'unsupported'
  // Keep permission denials (`not_allowed`) and transient activation/context errors (`security`)
  // distinct from browser incapability so desktop permission guidance stays intact.
  return 'other'
}

/** Preserve transient user activation and the caller's synchronous launch failure contract. */
export function startDirectoryPicker(
  options: StartDirectoryPickerOptions,
): DirectoryPickerRejection | Readonly<{ kind: 'pending'; result: Promise<DirectoryPickerResult> }> {
  const { windowPort, choiceId, attempt, trace } = options
  const now = options.now ?? (() => performance.now())
  const fields = { backend: 'file_system_access', choice_id: choiceId, picker_attempt: attempt }
  const start = now()
  emitOutputTrace(trace, 'output_reservation', { ...fields, transition: 'picker_requested' })
  const fail = (error: unknown, explicitReason?: DirectoryPickerRejectionReason): DirectoryPickerRejection => {
    const rejectedAt = now()
    const elapsed = rejectedAt - start
    const errorClass = classifyNativeError(error)
    const reason = explicitReason ?? classifyRejection(errorClass, elapsed)
    emitOutputTrace(trace, 'output_reservation', {
      ...fields, transition: 'picker_rejected', elapsed_ms: Math.round(elapsed), error_class: errorClass, reason,
    })
    return Object.freeze({ kind: 'rejected', error, reason, rejectedAt })
  }
  try {
    if (typeof windowPort.showDirectoryPicker !== 'function') {
      return fail(new DOMException('Folder picker is unavailable in this browser', 'NotSupportedError'), 'unsupported')
    }
    const picked = windowPort.showDirectoryPicker({ mode: 'readwrite' })
    const result = Promise.resolve(picked).then((handle): DirectoryPickerResult => {
      // Per spec, cancellation rejects with AbortError; resolving null/undefined indicates a broken host.
      if (handle == null) {
        return fail(new DOMException('Folder picker returned no directory handle', 'NotSupportedError'), 'unsupported')
      }
      emitOutputTrace(trace, 'output_reservation', {
        ...fields, transition: 'picker_selected', elapsed_ms: Math.round(now() - start),
      })
      return Object.freeze({ kind: 'selected', handle })
    }, error => fail(error))
    return Object.freeze({ kind: 'pending', result })
  } catch (error) {
    return fail(error)
  }
}
