import type { PeerRecoveryClock } from './contract'
import type { PeerPathNotice } from './wave'

const MINIMUM_REARM_DELAY_MILLISECONDS = 30_000

/** Tracks deduplicated path notices, deferred network-change rearms, and the inter-wave rearm timer. */
export class PeerRearmState {
  #lastMappingHintAt = Number.NEGATIVE_INFINITY
  #lastNetworkChangeHintAt = Number.NEGATIVE_INFINITY
  #pendingNetworkRearm = false
  #rearmTimer: AbortController | undefined

  acceptNotice(notice: PeerPathNotice, now: number): boolean {
    if (notice === 'network-changed') {
      if (now === this.#lastNetworkChangeHintAt) return false
      this.#lastNetworkChangeHintAt = now
      return true
    }
    if (now === this.#lastMappingHintAt) return false
    this.#lastMappingHintAt = now
    return true
  }

  markPendingNetworkRearm(): void {
    this.#pendingNetworkRearm = true
  }

  clearPendingNetworkRearm(): void {
    this.#pendingNetworkRearm = false
  }

  consumePendingNetworkRearm(): boolean {
    const pending = this.#pendingNetworkRearm
    this.#pendingNetworkRearm = false
    return pending
  }

  clearTimer(): void {
    this.#rearmTimer?.abort()
    this.#rearmTimer = undefined
  }

  reset(): void {
    this.#pendingNetworkRearm = false
    this.clearTimer()
  }

  scheduleTimer(clock: PeerRecoveryClock, budgetDelay: number, onFire: () => void): void {
    this.clearTimer()
    const timer = new AbortController()
    this.#rearmTimer = timer
    // A new wave is intentionally infrequent; a network change remains an immediate hint.
    const delay = Math.max(MINIMUM_REARM_DELAY_MILLISECONDS, budgetDelay)
    clock.sleep(delay, timer.signal).then(() => {
      if (!timer.signal.aborted) {
        if (this.#rearmTimer === timer) this.#rearmTimer = undefined
        onFire()
      }
    }).catch(() => undefined)
  }
}
