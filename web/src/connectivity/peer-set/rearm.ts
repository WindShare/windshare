import {
  browserPeerRecoveryClock,
  type PeerRecoveryClock,
  type PeerRecoveryRearmSource,
} from './contract'
import type { PeerPathNotice } from './wave'

export const MINIMUM_REARM_DELAY_MILLISECONDS = 30_000
// Browser network transitions commonly fire `online` and `navigator.connection`
// `change` milliseconds apart, or briefly flap offline before settling.
// Trailing-edge debouncing at the browser adapter emits one change after the
// interface settles without hiding subsequent real transitions in recovery policy.
export const BROWSER_REARM_DEBOUNCE_MILLISECONDS = 150
// Ignore sub-millisecond clock rounding when checking whether an active timer
// already targets the same deadline so repeated checks avoid timer churn.
const REARM_TIMER_DEADLINE_TOLERANCE_MILLISECONDS = 1

export interface BrowserNetworkConnection extends Pick<EventTarget, 'addEventListener' | 'removeEventListener'> {
  readonly type?: string
}

export interface BrowserPeerRecoveryRearmSourceOptions {
  readonly clock?: PeerRecoveryClock
  readonly debounceMilliseconds?: number
  readonly windowTarget?: Pick<EventTarget, 'addEventListener' | 'removeEventListener'>
  readonly connectionTarget?: BrowserNetworkConnection
  readonly isOnline?: () => boolean
}

export type PeerRearmNoticeSource =
  | 'mapping-ready'
  | 'remote-network-changed'
  | 'local-network-changed'

export type PeerNoticeDirective =
  | { readonly kind: 'ignore' }
  | { readonly kind: 'notify-wave'; readonly notice: PeerPathNotice }
  | { readonly kind: 'rearm-now' }

export interface PeerNoticeInput {
  readonly source: PeerRearmNoticeSource
  readonly now: number
  readonly waveActive: boolean
  readonly canRearmNow: boolean
  readonly allowNetworkRearm: boolean
}

const IGNORE: PeerNoticeDirective = Object.freeze({ kind: 'ignore' })
const NOTIFY_MAPPING: PeerNoticeDirective = Object.freeze({ kind: 'notify-wave', notice: 'mapping-ready' })
const NOTIFY_NETWORK_CHANGED: PeerNoticeDirective = Object.freeze({ kind: 'notify-wave', notice: 'network-changed' })
const REARM_NOW: PeerNoticeDirective = Object.freeze({ kind: 'rearm-now' })

/**
 * Translates browser connectivity events into settled local network-change
 * notices: emits on `offline -> online` recovery and `navigator.connection.type`
 * bearer switches, ignoring offline states and untyped/same-bearer
 * `navigator.connection` `change` events (such as Chromium NQE updates during
 * relay downloads), while trailing-debouncing companion `online` + `change` bursts.
 */
export class BrowserPeerRecoveryRearmSource implements PeerRecoveryRearmSource {
  readonly #clock: PeerRecoveryClock
  readonly #debounceMilliseconds: number
  readonly #windowTarget: Pick<EventTarget, 'addEventListener' | 'removeEventListener'> | undefined
  readonly #connectionTarget: BrowserNetworkConnection | undefined
  readonly #isOnline: (() => boolean) | undefined

  constructor(options: BrowserPeerRecoveryRearmSourceOptions = {}) {
    const debounce = options.debounceMilliseconds ?? BROWSER_REARM_DEBOUNCE_MILLISECONDS
    if (!Number.isSafeInteger(debounce) || debounce < 0) {
      throw new RangeError('Browser rearm debounce must be a non-negative safe integer')
    }
    this.#clock = options.clock ?? browserPeerRecoveryClock
    this.#debounceMilliseconds = debounce
    this.#windowTarget = options.windowTarget
    this.#connectionTarget = options.connectionTarget
    this.#isOnline = options.isOnline
  }

  subscribe(listener: () => void): () => void {
    const windowTarget = this.#windowTarget ?? defaultWindowTarget()
    const connection = this.#connectionTarget ?? browserNetworkConnection()
    const isOnline = this.#isOnline ?? defaultIsOnline
    let pending: AbortController | undefined
    let closed = false

    const isOffline = (): boolean => !isOnline() || connection?.type === 'none'
    let wasOffline = isOffline()
    let lastBearerType = connection?.type

    const cancelPending = (): void => {
      pending?.abort()
      pending = undefined
    }

    const emit = (): void => {
      if (closed || isOffline()) return
      try {
        listener()
      } catch {
        // Browser event delivery must remain outside recovery policy authority.
      }
    }

    const scheduleEmit = (): void => {
      if (closed) return
      if (this.#debounceMilliseconds === 0) {
        emit()
        return
      }
      cancelPending()
      const timer = new AbortController()
      pending = timer
      this.#clock.sleep(this.#debounceMilliseconds, timer.signal).then(() => {
        if (pending === timer) pending = undefined
        if (!timer.signal.aborted) emit()
      }).catch(() => undefined)
    }

    const onOffline = (): void => {
      wasOffline = true
      if (connection !== undefined) lastBearerType = connection.type
      cancelPending()
    }

    const onOnline = (): void => {
      if (isOffline()) {
        onOffline()
        return
      }
      wasOffline = false
      if (connection !== undefined) lastBearerType = connection.type
      scheduleEmit()
    }

    const onConnectionChange = (): void => {
      if (isOffline()) {
        onOffline()
        return
      }
      const nextBearerType = connection?.type
      const recoveredFromOffline = wasOffline
      const bearerSwitched = nextBearerType !== undefined &&
        lastBearerType !== undefined &&
        nextBearerType !== lastBearerType
      wasOffline = false
      lastBearerType = nextBearerType
      // Chromium fires `navigator.connection` `change` on routine RTT/downlink
      // estimator updates during relay downloads and omits `connection.type` on
      // desktop. Require offline recovery or an explicit bearer switch so relay
      // downloads never churn recovery budgets or ICE facts.
      if (recoveredFromOffline || bearerSwitched) scheduleEmit()
    }

    windowTarget?.addEventListener('online', onOnline)
    windowTarget?.addEventListener('offline', onOffline)
    connection?.addEventListener('change', onConnectionChange)
    return () => {
      closed = true
      cancelPending()
      windowTarget?.removeEventListener('online', onOnline)
      windowTarget?.removeEventListener('offline', onOffline)
      connection?.removeEventListener('change', onConnectionChange)
    }
  }
}

/**
 * Owns recovery rearm scheduling across waves: per-source notice deduplication,
 * deferred mid-wave network-change rearms, platform rearm-source subscription,
 * and the anchored inter-wave cooldown / budget-refill timer.
 */
export class PeerRecoveryRearmer {
  #lastMappingNoticeAt = Number.NEGATIVE_INFINITY
  #lastRemoteNetworkChangeAt = Number.NEGATIVE_INFINITY
  #lastLocalNetworkChangeAt = Number.NEGATIVE_INFINITY
  #lastExhaustedWaveEndedAt = Number.NEGATIVE_INFINITY
  #pendingNetworkRearm = false
  #timer: AbortController | undefined
  #timerDeadline: number | undefined
  #unsubscribeSource: (() => void) | undefined

  attachSource(source: PeerRecoveryRearmSource | undefined, onLocalNetworkChange: () => void): void {
    if (source === undefined) return
    try {
      this.#unsubscribeSource = source.subscribe(onLocalNetworkChange)
    } catch {
      // A platform event adapter is observational input and cannot alter recovery authority.
    }
  }

  onNotice(input: PeerNoticeInput): PeerNoticeDirective {
    if (input.source === 'mapping-ready') {
      if (input.now === this.#lastMappingNoticeAt) return IGNORE
      this.#lastMappingNoticeAt = input.now
      return input.waveActive ? NOTIFY_MAPPING : IGNORE
    }
    if (this.#isDuplicateNetworkNotice(input.source, input.now)) return IGNORE
    if (input.waveActive) {
      this.#recordNetworkNotice(input.source, input.now)
      if (input.allowNetworkRearm) this.#pendingNetworkRearm = true
      return NOTIFY_NETWORK_CHANGED
    }
    if (!input.allowNetworkRearm || !input.canRearmNow) return IGNORE
    this.#recordNetworkNotice(input.source, input.now)
    return REARM_NOW
  }

  onWaveStarted(): void {
    this.#clearTimer()
  }

  onAttemptReserved(): void {
    this.#pendingNetworkRearm = false
  }

  onAdmitted(): void {
    // A healthy direct admission retires any cooldown anchor from an earlier
    // exhausted wave so a later detachment waits only for actual token refill.
    this.#lastExhaustedWaveEndedAt = Number.NEGATIVE_INFINITY
    this.#pendingNetworkRearm = false
    this.#clearTimer()
  }

  recordExhaustedWaveEnd(now: number): void {
    this.#lastExhaustedWaveEndedAt = now
  }

  consumePendingNetworkRearm(canRearmNow: boolean): boolean {
    const pending = this.#pendingNetworkRearm
    this.#pendingNetworkRearm = false
    return pending && canRearmNow
  }

  scheduleWait(clock: PeerRecoveryClock, now: number, budgetDelay: number, onFire: () => void): void {
    // Anchor the minimum inter-wave cooldown to when the previous wave actually
    // ended so repeated exhaustion checks never postpone an approaching refill,
    // and a freshly created supervisor facing a pre-depleted budget waits only
    // for token refill rather than an artificial inter-wave cooldown.
    const targetDeadline = Math.max(
      this.#lastExhaustedWaveEndedAt + MINIMUM_REARM_DELAY_MILLISECONDS,
      now + Math.max(0, budgetDelay),
    )
    const delay = Math.max(1, targetDeadline - now)
    const deadline = now + delay
    if (this.#timer !== undefined && this.#timerDeadline !== undefined &&
      Math.abs(this.#timerDeadline - deadline) <= REARM_TIMER_DEADLINE_TOLERANCE_MILLISECONDS) {
      return
    }
    this.#clearTimer()
    const timer = new AbortController()
    this.#timer = timer
    this.#timerDeadline = deadline
    clock.sleep(delay, timer.signal).then(() => {
      if (!timer.signal.aborted) {
        if (this.#timer === timer) {
          this.#timer = undefined
          this.#timerDeadline = undefined
        }
        onFire()
      }
    }).catch(() => undefined)
  }

  reset(): void {
    this.#pendingNetworkRearm = false
    this.#clearTimer()
  }

  dispose(): void {
    this.reset()
    this.#unsubscribeSource?.()
    this.#unsubscribeSource = undefined
  }

  #isDuplicateNetworkNotice(source: 'remote-network-changed' | 'local-network-changed', now: number): boolean {
    return source === 'local-network-changed'
      ? now === this.#lastLocalNetworkChangeAt
      : now === this.#lastRemoteNetworkChangeAt
  }

  #recordNetworkNotice(source: 'remote-network-changed' | 'local-network-changed', now: number): void {
    if (source === 'local-network-changed') this.#lastLocalNetworkChangeAt = now
    else this.#lastRemoteNetworkChangeAt = now
  }

  #clearTimer(): void {
    this.#timer?.abort()
    this.#timer = undefined
    this.#timerDeadline = undefined
  }
}

function defaultWindowTarget(): Pick<EventTarget, 'addEventListener' | 'removeEventListener'> | undefined {
  return typeof window !== 'undefined' && typeof window.addEventListener === 'function' ? window : undefined
}

function browserNetworkConnection(): BrowserNetworkConnection | undefined {
  if (typeof navigator === 'undefined') return undefined
  return (navigator as Navigator & { readonly connection?: BrowserNetworkConnection }).connection
}

function defaultIsOnline(): boolean {
  return typeof navigator === 'undefined' || navigator.onLine !== false
}
