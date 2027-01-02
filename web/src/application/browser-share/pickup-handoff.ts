import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import type { OpenedDelivery } from '../../pairing/receipt'
import type { PairingFailure } from '../../transport/pairing/socket'

export interface CapabilityRecipient {
  canAcceptCapability(): boolean
  acceptCapability(capability: Suite02CapabilityLink): boolean
}

type ExchangeTransition = 'pickup-discovery' | 'pickup-connected' | 'pickup-recovering'
  | 'pickup-receipt-sent' | 'pickup-receipt-failed'
  | `pickup-${PairingFailure['reason']}`

export type PickupTransition = ExchangeTransition | 'pickup-ready' | 'pickup-blocked' | 'pickup-cancelled'
  | 'pickup-proof-sent' | 'pickup-accepted' | 'pickup-rejected'

export const PICKUP_BLOCKED = Symbol('pickup-blocked')

export interface PickupIntent {
  readonly signal: AbortSignal
  record(transition: ExchangeTransition): void
  checkAdmission(): boolean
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

  function cancel(reason?: unknown) {
    if (phase === 'finished') return
    phase = 'finished'
    detach()
    controller.abort(reason)
  }

  function checkAdmission() {
    if (phase !== 'reserved' || signal.aborted) return false
    if (recipient.canAcceptCapability()) return !signal.aborted
    cancel(PICKUP_BLOCKED)
    record('pickup-blocked')
    return false
  }

  return {
    signal, cancel, record, checkAdmission,
    sendProof(send) {
      if (!checkAdmission()) return false
      phase = 'sending'
      try {
        send()
        if (signal.aborted) return false
        phase = 'proved'
        record('pickup-proof-sent')
        return true
      } catch (error) {
        cancel(error)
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
