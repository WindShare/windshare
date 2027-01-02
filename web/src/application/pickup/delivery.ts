import { equalBytes } from '../../crypto/bytes'
import type { PairingContext } from '../../pairing/context'
import type { DeliveryReceiver } from '../../pairing/delivery'
import type { OpenedDelivery } from '../../pairing/receipt'
import type { DeliveryRecovery } from '../../pairing/recovery'
import type { AttemptID } from '../../pairing/wire'
import { PairingFailure, type JoinSocket } from '../../transport/pairing/socket'
import type { PickupIntent } from '../browser-share/pickup-handoff'
import type { PickupLifetime } from './lifetime'

const RESPONSE_MS = 5_000
const RECEIPT_MS = 3_000
// A closed peer can still occupy its route at the relay. Leave room for
// sender reconnects without exhausting the service's recovery rate limit.
const REJOIN_DELAYS_MS = [200, 500, 1_000, 2_000, 4_000, 4_000, 4_000] as const

interface Submitted {
  lifetime: PickupLifetime
  intent: PickupIntent
  context: PairingContext
  attempt: AttemptID
  delivery: DeliveryReceiver
}

export interface Delivery {
  socket: JoinSocket
  opened: OpenedDelivery
}

function interrupted(error: unknown) {
  return error instanceof PairingFailure && (error.reason === 'network' || error.reason === 'timeout')
}

export async function receiveDelivery(submitted: Submitted, socket: JoinSocket): Promise<Delivery> {
  let payload: Uint8Array
  try {
    payload = (await socket.read('delivered', RESPONSE_MS)).payload
  } catch (error) {
    if (!interrupted(error)) throw error
    return recover(submitted)
  }
  // Invalid ciphertext or confirmation is terminal. Never turn a failed
  // authentication into another attempt with the same code.
  return { socket, opened: await submitted.delivery.open(payload) }
}

async function rejoin({ lifetime, context, attempt }: Submitted) {
  const socket = await lifetime.connect(context.endpoint)
  socket.send({ kind: 'rejoin', slot: context.slot, attempt })
  try {
    const { proof } = await socket.read('recoveryProof', RESPONSE_MS)
    return { socket, proof }
  } catch (error) {
    // A sender observing Retry-After has no route yet. Only a rejoin of the
    // submitted attempt may wait for it within the original delivery budget.
    if (error instanceof PairingFailure && error.reason === 'unavailable') return null
    throw error
  }
}

async function recover(submitted: Submitted): Promise<Delivery> {
  const { lifetime, intent, delivery } = submitted
  let verified: { proof: Uint8Array, recovery: DeliveryRecovery } | undefined
  for (const delay of REJOIN_DELAYS_MS) {
    lifetime.check()
    lifetime.disconnect()
    intent.record('pickup-recovering')
    await lifetime.pause(delay)
    try {
      const route = await rejoin(submitted)
      if (!route) continue
      const { socket, proof } = route
      // beginRecovery consumes the worker. A later reconnect must preserve
      // the verified proof and advance the original request counter.
      verified ??= { proof, recovery: await delivery.beginRecovery(proof) }
      if (!equalBytes(verified.proof, proof)) throw new PairingFailure('protocol')
      const request = await verified.recovery.request()
      try {
        lifetime.check()
        socket.send({ kind: 'recover', request })
      } finally {
        request.fill(0)
      }
      const { payload } = await socket.read('delivered', RESPONSE_MS)
      return { socket, opened: await verified.recovery.open(payload) }
    } catch (error) {
      if (error instanceof PairingFailure && error.reason === 'busy') continue
      if (!interrupted(error)) throw error
    }
  }
  throw new PairingFailure('network')
}

async function sendReceipt(lifetime: PickupLifetime, socket: JoinSocket, tag: Promise<Uint8Array>) {
  const receipt = await tag
  try {
    lifetime.check()
    socket.send({ kind: 'acknowledge', receipt })
  } finally {
    receipt.fill(0)
  }
}

// The relay closes on Finish. A lost receipt must never revoke accepted
// authority, delay JOIN, or open a new authentication.
export async function acknowledge(lifetime: PickupLifetime, intent: PickupIntent, { socket, opened }: Delivery) {
  let sent = false
  try {
    lifetime.limit(RECEIPT_MS)
    await lifetime.run(async () => {
      await sendReceipt(lifetime, socket, opened.receipt())
      sent = true
      intent.record('pickup-receipt-sent')
      const duplicate = await socket.read('delivered', RECEIPT_MS)
      await sendReceipt(lifetime, socket, opened.replayReceipt(duplicate.payload))
    })
  } catch {
    if (!sent) intent.record('pickup-receipt-failed')
  } finally {
    opened.destroy()
    lifetime.close()
  }
}
