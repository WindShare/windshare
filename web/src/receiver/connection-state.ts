import type { RelayWaitContext } from './relay-selection/recovery'
import { recoveryDecision, shareEndReason } from './recovery-failure'

export type ReceiverReconnectActivity = RelayWaitContext & (
  | Readonly<{ kind: 'connecting' }>
  | Readonly<{
      kind: 'waiting'
      reason: 'backoff' | 'capacity' | 'server' | 'bandwidth'
      /** Deadline on the reconnect clock; rendering must not restart the wait. */
      retryAt: number
      manualRetry?: 'recheck-stop'
    }>
)

export function canRetryConnection(activity: ReceiverReconnectActivity): boolean {
  return activity.kind === 'waiting' && (activity.reason === 'backoff' || activity.manualRetry === 'recheck-stop')
}

export type ReceiverConnectionSnapshot =
  | Readonly<{ kind: 'connected' }>
  | Readonly<{ kind: 'reconnecting'; activity: ReceiverReconnectActivity }>
  | Readonly<{ kind: 'ended'; reason: 'share-replaced' | 'share-stopped' }>
  | Readonly<{ kind: 'unavailable'; reason: 'recovery-exhausted' | 'protocol-failed' | 'access-denied' }>

export class ReceiverConnectionState {
  readonly #listeners = new Set<(snapshot: ReceiverConnectionSnapshot) => void>()
  #snapshot: ReceiverConnectionSnapshot = Object.freeze({ kind: 'connected' })

  subscribe(listener: (snapshot: ReceiverConnectionSnapshot) => void): () => void {
    this.#listeners.add(listener)
    try { listener(this.#snapshot) } catch { /* Connection observation is passive. */ }
    return () => this.#listeners.delete(listener)
  }

  connected(): void { this.#publish(Object.freeze({ kind: 'connected' })) }
  reconnecting(activity: ReceiverReconnectActivity): void {
    this.#publish(Object.freeze({ kind: 'reconnecting', activity: Object.freeze(activity) }))
  }

  failed(error: unknown): void {
    const decision = recoveryDecision(error)
    if (decision.kind === 'ended') {
      const reason = shareEndReason(decision.evidence)
      this.#publish(Object.freeze({ kind: 'ended', reason }))
      return
    }
    const denied = decision.kind === 'refused' && decision.reason === 'access-denied'
    this.#publish(Object.freeze({ kind: 'unavailable', reason: denied ? 'access-denied' : 'protocol-failed' }))
  }

  close(): void { this.#listeners.clear() }

  #publish(snapshot: ReceiverConnectionSnapshot): void {
    if (JSON.stringify(snapshot) === JSON.stringify(this.#snapshot)) return
    this.#snapshot = snapshot
    for (const listener of this.#listeners) {
      try { listener(snapshot) } catch { /* Observers cannot revoke session authority. */ }
    }
  }
}
