import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import type { OpenedDelivery } from '../../pairing/receipt'

export interface CapabilityRecipient {
  canAcceptCapability(): boolean
  acceptCapability(capability: Suite02CapabilityLink): boolean
}

export type PickupPreparation =
  | { kind: 'restricted' | 'blocked' | 'cancelled' | 'unavailable' }
  | { kind: 'ready'; intent: PickupIntent }

export type PickupTransition = 'pickup-ready' | 'pickup-blocked' | 'pickup-cancelled'
  | 'pickup-unavailable' | 'pickup-proof-sent' | 'pickup-accepted' | 'pickup-rejected'

export interface PickupIntent {
  readonly signal: AbortSignal
  sendProof(send: () => void): boolean
  accept(delivery: OpenedDelivery): boolean
  cancel(): void
}

/** The proof can consume a one-time code. Admission and the socket write must share a turn. */
export function pickupIntent(
  controller: AbortController, recipient: CapabilityRecipient, detach: () => void,
  record: (transition: PickupTransition) => void,
): PickupIntent {
  const { signal } = controller
  let phase: 'reserved' | 'sending' | 'proved' | 'finished' = 'reserved'

  function cancel() {
    if (phase === 'finished') return
    phase = 'finished'
    detach()
    controller.abort()
  }

  return {
    signal, cancel,
    sendProof(send) {
      if (phase !== 'reserved' || signal.aborted) return false
      if (!recipient.canAcceptCapability()) {
        cancel()
        return false
      }
      phase = 'sending'
      try {
        send()
        if (signal.aborted) return false
        phase = 'proved'
        record('pickup-proof-sent')
        return true
      } catch (error) {
        cancel()
        throw error
      }
    },
    accept(delivery) {
      if (phase !== 'proved' || signal.aborted) return false
      // JOIN publishes synchronously. A listener may start another pickup,
      // which must not abort this delivery's independent receipt.
      phase = 'finished'
      detach()
      const accepted = delivery.accept(capability => recipient.acceptCapability(capability))
      record(accepted ? 'pickup-accepted' : 'pickup-rejected')
      return accepted
    },
  }
}
