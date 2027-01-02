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
const SENDER_RESUME_GRACE_MS = 4_000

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

function retryRejoin(error: unknown, waited: number) {
  if (interrupted(error)) return true
  if (!(error instanceof PairingFailure)) return false
  // During a sender lease resume the relay has no active sender and responds
  // Unavailable. This exception applies only to an existing submitted route.
  return error.reason === 'busy' || (error.reason === 'unavailable' && waited < SENDER_RESUME_GRACE_MS)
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

async function recover({ lifetime, intent, context, attempt, delivery }: Submitted): Promise<Delivery> {
  let verified: { proof: Uint8Array, recovery: DeliveryRecovery } | undefined
  const started = lifetime.now()
  for (const delay of REJOIN_DELAYS_MS) {
    lifetime.check()
    lifetime.disconnect()
    intent.record('pickup-recovering')
    await lifetime.pause(delay)
    try {
      const socket = await lifetime.connect(context.endpoint)
      socket.send({ kind: 'rejoin', slot: context.slot, attempt })
      const { proof } = await socket.read('recoveryProof', RESPONSE_MS)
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
      if (!retryRejoin(error, lifetime.now() - started)) throw error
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
