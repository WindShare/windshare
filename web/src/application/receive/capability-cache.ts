import {
  estimateAvailableStorageBytes,
  probeBrowserOutputCapabilities,
  shortcutArchiveResolver,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
} from '../../output/backends/contract'
import type { DirectoryPickerRejection } from '../../output/backends/directory-picker'
import { emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import { classifyNativeError, type NativeErrorClass } from '../../transfer/fault'
import type { BrowserCapabilitiesState } from './contracts'

// A WebView can use a standard browser user agent. Require a burst of immediate
// aborts before changing the recommendation on an otherwise available picker.
const PICKER_ABORT_THRESHOLD = 3
const PICKER_ABORT_WINDOW_MS = 5_000
type PickerDowngrade = 'unverified' | 'unavailable'

export interface BrowserCapabilityCacheOptions {
  readonly windowPort: BrowserOutputWindow
  readonly signal: AbortSignal
  readonly outputTrace?: OutputTraceSource
  readonly isDisposed: () => boolean
  readonly onStateChange: () => void
  readonly onRecovered?: () => void
}

/**
 * Coordinator-scoped browser capability probe cache.
 * Static browser features are probed once per session, while dynamic OPFS
 * storage availability refreshes silently in the background after mutations.
 */
export class BrowserCapabilityCache {
  readonly #windowPort: BrowserOutputWindow
  readonly #signal: AbortSignal
  readonly #outputTrace: OutputTraceSource | undefined
  readonly #isDisposed: () => boolean
  readonly #onStateChange: () => void
  readonly #onRecovered: (() => void) | undefined
  #value: BrowserOutputCapabilities | undefined
  #shortcutArchive: ReturnType<typeof shortcutArchiveResolver> = null
  #pending: Promise<void> | undefined
  #state: BrowserCapabilitiesState = 'probing'
  #storageRefreshEpoch = 0
  #immediatePickerAborts: number[] = []

  constructor(options: BrowserCapabilityCacheOptions) {
    this.#windowPort = options.windowPort
    this.#signal = options.signal
    this.#outputTrace = options.outputTrace
    this.#isDisposed = options.isDisposed
    this.#onStateChange = options.onStateChange
    this.#onRecovered = options.onRecovered
  }

  get state(): BrowserCapabilitiesState {
    return this.#state
  }

  get value(): BrowserOutputCapabilities | undefined {
    return this.#value
  }

  get shortcutArchive() {
    return this.#shortcutArchive
  }

  #setCapabilities(value: BrowserOutputCapabilities): void {
    this.#value = value
    // Keep the resolver tied to one immutable budget so progress updates do not invalidate file rows.
    this.#shortcutArchive = shortcutArchiveResolver(value)
  }

  /** Wait for readiness only. A concurrent quota refresh can supersede the initial probe. */
  ensure(): Promise<void> {
    if (this.#value !== undefined) return Promise.resolve()
    if (this.#pending !== undefined) return this.#pending
    const recovering = this.#state === 'failed'
    this.#pending = probeBrowserOutputCapabilities(this.#windowPort, this.#signal, this.#outputTrace).then(
      caps => this.#handleProbeSuccess(caps, recovering),
      (error: unknown) => this.#handleProbeFailure(error),
    )
    if (recovering) {
      this.#state = 'probing'
      this.#onStateChange()
    }
    return this.#pending
  }

  retry(onError?: (error: unknown) => void): void {
    if (this.#isDisposed() || this.#value !== undefined) return
    void this.ensure().catch((error: unknown) => {
      if (!this.#isDisposed()) onError?.(error)
    })
  }

  assessPickerRejection(rejection: DirectoryPickerRejection): 'cancel' | 'report' | PickerDowngrade {
    const { reason, rejectedAt } = rejection
    if (reason !== 'immediate-abort') this.#immediatePickerAborts = []
    if (reason === 'abort') return 'cancel'
    if (reason === 'other') return 'report'
    if (reason === 'unsupported' || this.#value?.directoryPicker === 'unverified') return 'unavailable'

    this.#immediatePickerAborts = this.#immediatePickerAborts.filter(at => rejectedAt - at <= PICKER_ABORT_WINDOW_MS)
    this.#immediatePickerAborts.push(rejectedAt)
    return this.#immediatePickerAborts.length >= PICKER_ABORT_THRESHOLD ? 'unverified' : 'cancel'
  }

  markDirectoryPickerSelected(): boolean {
    this.#immediatePickerAborts = []
    const caps = this.#value
    if (this.#isDisposed() || caps === undefined || caps.directoryPicker !== 'unverified') {
      return false
    }
    this.#setCapabilities(Object.freeze({ ...caps, directoryPicker: 'available' }))
    this.#onStateChange()
    return true
  }

  /** Keep an unverified picker selectable so a successful manual pick can restore its priority. */
  downgradeDirectoryPicker(target: PickerDowngrade, errorClass: NativeErrorClass): boolean {
    const caps = this.#value
    if (this.#isDisposed() || caps === undefined || caps.directoryPicker === 'unavailable' || caps.directoryPicker === target) {
      return false
    }
    this.#setCapabilities(Object.freeze({ ...caps, directoryPicker: target }))
    emitOutputTrace(this.#outputTrace, 'output_reservation', {
      backend: 'file_system_access',
      transition: target === 'unverified' ? 'picker_unverified' : 'capability_downgraded',
      ...(target === 'unverified'
        ? { immediate_aborts: this.#immediatePickerAborts.length, window_ms: PICKER_ABORT_WINDOW_MS }
        : {}),
      error_class: errorClass,
    })
    this.#immediatePickerAborts = []
    this.#onStateChange()
    return true
  }

  /**
   * Clears cached OPFS support after a deterministic `NotSupportedError` during zero-write
   * worker initialization (e.g. pre-Safari-16.4 async handles). Transient or ambiguous faults
   * (`dom_unknown`, `quota_exceeded`, lock contention) must never call this method.
   */
  markOpfsUnsupported(): void {
    if (this.#isDisposed()) return
    this.#storageRefreshEpoch += 1
    if (this.#value === undefined || !this.#value.opfs) return
    this.#setCapabilities(Object.freeze({ ...this.#value, opfs: false, availableStorageBytes: null }))
    emitOutputTrace(this.#outputTrace, 'output_reservation', {
      backend: 'origin_private',
      transition: 'capability_downgraded',
      error_class: 'not_supported',
    })
    this.#onStateChange()
  }

  async refreshStorageEstimate(): Promise<void> {
    if (this.#isDisposed() || this.#value === undefined || !this.#value.opfs) return
    if (typeof this.#windowPort.navigator?.storage?.estimate !== 'function') return
    const epoch = ++this.#storageRefreshEpoch
    let nextBytes: bigint | null
    try {
      nextBytes = await estimateAvailableStorageBytes(this.#windowPort)
    } catch (error) {
      this.#traceFailure('storage_estimate_failed', error)
      return
    }
    if (this.#isDisposed() || epoch !== this.#storageRefreshEpoch || this.#value === undefined) return
    // Preserve the last known quota when a background estimate fails or returns non-finite numbers.
    if (nextBytes === null || nextBytes === this.#value.availableStorageBytes) return
    this.#setCapabilities(Object.freeze({ ...this.#value, availableStorageBytes: nextBytes }))
    this.#onStateChange()
  }

  #handleProbeSuccess(caps: BrowserOutputCapabilities, recovering: boolean): void {
    this.#pending = undefined
    if (this.#isDisposed()) return
    this.#setCapabilities(caps)
    this.#state = 'ready'
    this.#onStateChange()
    if (recovering) this.#onRecovered?.()
  }

  #handleProbeFailure(error: unknown): never {
    this.#pending = undefined
    if (!this.#isDisposed()) {
      this.#state = 'failed'
      this.#traceFailure('capability_probe_failed', error)
      this.#onStateChange()
    }
    throw error
  }

  #traceFailure(transition: string, error: unknown): void {
    emitOutputTrace(this.#outputTrace, 'output_reservation', {
      transition,
      error_class: classifyNativeError(error),
    })
  }
}
