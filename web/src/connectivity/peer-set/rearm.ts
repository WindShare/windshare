import type { PeerRecoveryClock, PeerRecoveryRearmSource } from './contract'
import type { PeerPathNotice } from './wave'

export const MINIMUM_REARM_DELAY_MILLISECONDS = 30_000
// Browser network transitions commonly fire `online` and `navigator.connection`
// `change` milliseconds apart. Coalescing a short local burst prevents a single
// switch from chaining two back-to-back waves when direct P2P is unreachable.
export const LOCAL_NETWORK_CHANGE_COALESCE_MILLISECONDS = 1_000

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

export class BrowserPeerRecoveryRearmSource implements PeerRecoveryRearmSource {
  subscribe(listener: () => void): () => void {
    const notify = () => {
      try {
        listener()
      } catch {
        // Browser event delivery must remain outside recovery policy authority.
      }
    }
    window.addEventListener('online', notify)
    const connection = browserNetworkConnection()
    connection?.addEventListener('change', notify)
    return () => {
      window.removeEventListener('online', notify)
      connection?.removeEventListener('change', notify)
    }
  }
}

/**
 * Owns recovery rearm scheduling across waves: per-source notice coalescing,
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
    if (!this.#acceptNetworkNotice(input.source, input.now)) return IGNORE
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
      Math.abs(this.#timerDeadline - deadline) <= 1) {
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

  #acceptNetworkNotice(source: 'remote-network-changed' | 'local-network-changed', now: number): boolean {
    if (source === 'local-network-changed') {
      return now - this.#lastLocalNetworkChangeAt >= LOCAL_NETWORK_CHANGE_COALESCE_MILLISECONDS
    }
    return now !== this.#lastRemoteNetworkChangeAt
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

function browserNetworkConnection(): EventTarget | undefined {
  return (navigator as Navigator & { readonly connection?: EventTarget }).connection
}
