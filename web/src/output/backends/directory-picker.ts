import { classifyNativeError, type NativeErrorClass } from '../../transfer/fault'
import { emitOutputTrace, type OutputTraceSource } from '../diagnostics'
import type { BrowserOutputCapabilities, BrowserOutputWindow } from './contract'

const ANDROID_WEBVIEW = /\bAndroid\b.*(?:;\s*wv\b|\bVia\/)/i

export function directoryPickerProfile(userAgent = ''): Pick<BrowserOutputCapabilities, 'preferredTreeFormat'> {
  // WebView delegates folder selection to the host app, which can cancel without showing a dialog.
  return ANDROID_WEBVIEW.test(userAgent) ? { preferredTreeFormat: 'zip-archive' } : {}
}

// An abort before a human could interact is a ranking hint only. Never infer consent to download.
const IMMEDIATE_ABORT_MS = 100

export interface DirectoryPickerRejection {
  readonly kind: 'rejected'
  readonly error: unknown
  readonly reason: 'abort' | 'immediate-abort' | 'unavailable' | 'other'
}

export type DirectoryPickerResult =
  | Readonly<{ kind: 'selected'; handle: FileSystemDirectoryHandle }>
  | DirectoryPickerRejection

function rejectionReason(errorClass: NativeErrorClass, elapsed: number): DirectoryPickerRejection['reason'] {
  if (errorClass === 'abort') return elapsed < IMMEDIATE_ABORT_MS ? 'immediate-abort' : 'abort'
  if (errorClass === 'not_supported' || errorClass === 'security' || errorClass === 'not_allowed') return 'unavailable'
  return 'other'
}

/** Preserve transient user activation and the caller's synchronous launch failure contract. */
export function startDirectoryPicker(
  windowPort: BrowserOutputWindow,
  choiceId: string,
  attempt: number,
  trace?: OutputTraceSource,
): DirectoryPickerRejection | Readonly<{ kind: 'pending'; result: Promise<DirectoryPickerResult> }> {
  const fields = { backend: 'file_system_access', choice_id: choiceId, picker_attempt: attempt }
  const start = performance.now()
  emitOutputTrace(trace, 'output_reservation', { ...fields, transition: 'picker_requested' })
  const rejected = (error: unknown): DirectoryPickerRejection => {
    const elapsed = performance.now() - start
    const errorClass = classifyNativeError(error)
    const reason = rejectionReason(errorClass, elapsed)
    emitOutputTrace(trace, 'output_reservation', {
      ...fields, transition: 'picker_rejected', elapsed_ms: Math.round(elapsed), error_class: errorClass, reason,
    })
    return { kind: 'rejected', error, reason }
  }
  try {
    if (typeof windowPort.showDirectoryPicker !== 'function') {
      throw new DOMException('Folder picker is unavailable in this browser', 'NotSupportedError')
    }
    const picked = windowPort.showDirectoryPicker({ mode: 'readwrite' })
    const result = Promise.resolve(picked).then((handle): DirectoryPickerResult => {
      // An empty host response must never count as a successful pick or reach storage.
      if (handle == null) return rejected(new DOMException('No folder was selected', 'AbortError'))
      emitOutputTrace(trace, 'output_reservation', {
        ...fields, transition: 'picker_selected', elapsed_ms: Math.round(performance.now() - start),
      })
      return { kind: 'selected', handle }
    }, rejected)
    return { kind: 'pending', result }
  } catch (error) {
    return rejected(error)
  }
}
