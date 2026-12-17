import {
  estimateAvailableStorageBytes,
  probeBrowserOutputCapabilities,
  probeOpfsCapability,
  type BrowserOutputCapabilities,
  type BrowserOutputWindow,
} from '../../output/backends/contract'
import { emitOutputTrace, type OutputTraceSource } from '../../output/diagnostics'
import type { NativeSupportProbeResult } from '../../output/native-object/contracts'
import { classifyNativeError, type NativeErrorClass } from '../../transfer/fault'
import type { BrowserCapabilitiesState } from './contracts'

export interface BrowserCapabilityCacheOptions {
  readonly windowPort: BrowserOutputWindow
  readonly signal: AbortSignal
  readonly outputTrace?: OutputTraceSource
  readonly isDisposed: () => boolean
  readonly onStateChange: () => void
  readonly onRecovered?: () => void
  readonly onCapabilitiesChanged?: () => void
}

/**
 * Coordinator-scoped browser capability probe cache.
 * Static browser features are probed once per session, transient OPFS probe timeouts
 * can be retried silently on subsequent warmups, and dynamic OPFS storage availability
 * refreshes in the background after mutations.
 */
export class BrowserCapabilityCache {
  readonly #windowPort: BrowserOutputWindow
  readonly #signal: AbortSignal
  readonly #outputTrace: OutputTraceSource | undefined
  readonly #isDisposed: () => boolean
  readonly #onStateChange: () => void
  readonly #onRecovered: (() => void) | undefined
  readonly #onCapabilitiesChanged: (() => void) | undefined
  #value: BrowserOutputCapabilities | undefined
  #pending: Promise<BrowserOutputCapabilities> | undefined
  #opfsReprobe: Promise<void> | undefined
  #opfsNeedsReprobe = false
  #opfsEpoch = 0
  #state: BrowserCapabilitiesState = 'probing'
  #storageRefreshEpoch = 0

  constructor(options: BrowserCapabilityCacheOptions) {
    this.#windowPort = options.windowPort
    this.#signal = options.signal
    this.#outputTrace = options.outputTrace
    this.#isDisposed = options.isDisposed
    this.#onStateChange = options.onStateChange
    this.#onRecovered = options.onRecovered
    this.#onCapabilitiesChanged = options.onCapabilitiesChanged
  }

  get state(): BrowserCapabilitiesState {
    return this.#state
  }

  get value(): BrowserOutputCapabilities | undefined {
    return this.#value
  }

  ensure(): Promise<BrowserOutputCapabilities> {
    if (this.#value !== undefined) return Promise.resolve(this.#value)
    if (this.#pending !== undefined) return this.#pending
    const recovering = this.#state === 'failed'
    if (this.#state !== 'probing') {
      this.#state = 'probing'
      this.#onStateChange()
    }
    let opfsOutcome: NativeSupportProbeResult | undefined
    const pending = probeBrowserOutputCapabilities(this.#windowPort, this.#signal, {
      ...(this.#outputTrace === undefined ? {} : { trace: this.#outputTrace }),
      onOpfsOutcome: outcome => { opfsOutcome = outcome },
    })
    this.#pending = pending
    return pending.then(
      caps => this.#handleProbeSuccess(pending, caps, recovering, opfsOutcome),
      (error: unknown) => this.#handleProbeFailure(pending, error),
    )
  }

  retry(onError?: (error: unknown) => void): void {
    if (this.#isDisposed() || this.#value !== undefined) return
    void this.ensure().catch((error: unknown) => {
      if (!this.#isDisposed()) onError?.(error)
    })
  }

  refreshReadyCapabilities(): Promise<void> {
    if (this.#isDisposed() || this.#value === undefined) return Promise.resolve()
    if (this.#opfsNeedsReprobe) return this.#reprobeOpfs()
    return this.refreshStorageEstimate()
  }

  markOpfsUnavailable(errorClass: NativeErrorClass): void {
    if (this.#isDisposed()) return
    this.#opfsNeedsReprobe = false
    this.#opfsEpoch += 1
    this.#storageRefreshEpoch += 1
    if (this.#value === undefined || !this.#value.opfs) return
    this.#value = Object.freeze({ ...this.#value, opfs: false, availableStorageBytes: null })
    emitOutputTrace(this.#outputTrace, 'output_reservation', {
      backend: 'origin_private',
      transition: 'capability_downgraded',
      error_class: errorClass,
    })
    this.#onStateChange()
    this.#onCapabilitiesChanged?.()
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
    this.#value = Object.freeze({ ...this.#value, availableStorageBytes: nextBytes })
    this.#onStateChange()
    this.#onCapabilitiesChanged?.()
  }

  #reprobeOpfs(): Promise<void> {
    if (this.#opfsReprobe !== undefined) return this.#opfsReprobe
    const epoch = ++this.#opfsEpoch
    const run = (async () => {
      try {
        const result = await probeOpfsCapability(
          this.#windowPort,
          this.#signal,
          this.#outputTrace === undefined ? undefined : { trace: this.#outputTrace },
        )
        if (this.#isDisposed() || epoch !== this.#opfsEpoch || this.#value === undefined) return
        if (result.kind === 'transient') return
        this.#opfsNeedsReprobe = false
        if (result.kind === 'unavailable') return
        const availableStorageBytes = result.kind === 'quota-exceeded' ? 0n : result.availableStorageBytes
        this.#value = Object.freeze({ ...this.#value, opfs: true, availableStorageBytes })
        this.#onStateChange()
        this.#onCapabilitiesChanged?.()
      } catch {
        // Keep the transient reprobe flag intact when aborted or interrupted so a later warmup can retry.
      }
    })()
    this.#opfsReprobe = run.finally(() => {
      if (this.#opfsReprobe === run) this.#opfsReprobe = undefined
    })
    return this.#opfsReprobe
  }

  #handleProbeSuccess(
    pending: Promise<BrowserOutputCapabilities>,
    caps: BrowserOutputCapabilities,
    recovering: boolean,
    opfsOutcome: NativeSupportProbeResult | undefined,
  ): BrowserOutputCapabilities {
    if (this.#pending === pending) this.#pending = undefined
    if (this.#isDisposed()) return caps
    this.#value = caps
    this.#opfsNeedsReprobe = opfsOutcome?.kind === 'transient'
    this.#state = 'ready'
    this.#onStateChange()
    if (recovering) this.#onRecovered?.()
    return caps
  }

  #handleProbeFailure(
    pending: Promise<BrowserOutputCapabilities>,
    error: unknown,
  ): never {
    if (this.#pending === pending) this.#pending = undefined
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
