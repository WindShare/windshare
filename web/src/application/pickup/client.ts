import type { PairingCode } from '../../pairing/code'
import { pairingContext } from '../../pairing/context'
import { startReceiver } from '../../pairing/receiver'
import { browserClock, PairingFailure, type PairingClock } from '../../transport/pairing/socket'
import type { WebSocketFactory } from '../../transport/websocket'
import { PICKUP_BLOCKED, type PickupIntent } from '../browser-share/pickup-handoff'
import { acknowledge, receiveDelivery, type Delivery } from './delivery'
import { resolvePickup } from './discovery'
import { PickupLifetime } from './lifetime'

export { pickupIntent } from '../browser-share/pickup-handoff'
export { PairingCode } from '../../pairing/code'

const PREPARATION_MS = 20_000
// Match the sender's handshake and pending receipt windows. Neither the
// service nor a replacement socket can extend these deadlines.
const HANDSHAKE_MS = 15_000
const DELIVERY_MS = 30_000

export type PickupInterruption = { kind: 'restricted' | 'blocked' | 'cancelled' | 'unavailable' }

export type PickupResult =
  | PickupInterruption
  | { kind: 'accepted' | 'rejected' }
  | { kind: 'failed', reason: PairingFailure['reason'], proofSent: boolean }

export interface PickupDependencies {
  readonly fetch?: typeof fetch
  readonly socketFactory?: WebSocketFactory
  readonly clock?: PairingClock
  readonly start?: typeof startReceiver
}

type Phase = 'preparation' | 'handshake' | 'submitted'

function failure(intent: PickupIntent, phase: Phase, error: unknown): PickupResult {
  if (intent.signal.reason === PICKUP_BLOCKED) return { kind: 'blocked' }
  if (intent.signal.aborted && !(intent.signal.reason instanceof PairingFailure)) return { kind: 'cancelled' }
  if (phase === 'preparation' && !(error instanceof PairingFailure)) {
    intent.record('pickup-unavailable')
    return { kind: 'unavailable' }
  }
  const reason = error instanceof PairingFailure ? error.reason : 'protocol'
  intent.record(`pickup-${reason}`)
  return { kind: 'failed', reason, proofSent: phase === 'submitted' }
}

export async function receivePickup(
  intent: PickupIntent, pageURL: string, code: PairingCode, dependencies: PickupDependencies = {},
): Promise<PickupResult> {
  if (intent.signal.aborted) return { kind: 'cancelled' }
  const lifetime = new PickupLifetime(
    intent.signal, dependencies.socketFactory ?? (url => new WebSocket(url)), dependencies.clock ?? browserClock,
  )
  const start = dependencies.start ?? startReceiver
  let phase: Phase = 'preparation'

  async function exchange(): Promise<Delivery> {
    const service = await resolvePickup(pageURL, lifetime, intent, dependencies.fetch)
    lifetime.check()
    if (!intent.checkAdmission()) throw new PairingFailure('unavailable')
    lifetime.limit(PREPARATION_MS)
    const context = await pairingContext(service, code.slot())
    lifetime.check()
    // Derive locally first. A blocked worker or failed WASM load must never
    // reserve a sender attempt or leave an idle connection at the relay.
    const { pA, receiver } = await start(context, code, lifetime.signal)
    phase = 'handshake'
    const socket = await lifetime.connect(context.endpoint)
    intent.record('pickup-connected')
    // A download can start during key derivation. A sender that releases
    // WSP2 already charges a failed attempt on disconnect.
    if (!intent.checkAdmission()) throw new PairingFailure('unavailable')
    lifetime.limit(HANDSHAKE_MS)
    socket.send({ kind: 'join', slot: context.slot, point: pA })
    const { attempt, point } = await socket.read('answered', HANDSHAKE_MS)
    const { cA, delivery } = await receiver.initiate(point)
    try {
      lifetime.check()
      if (!intent.sendProof(() => {
        lifetime.check()
        socket.send({ kind: 'prove', proof: cA })
        phase = 'submitted'
      })) throw new PairingFailure('unavailable')
    } finally {
      cA.fill(0)
    }
    lifetime.limit(DELIVERY_MS)
    return receiveDelivery({ lifetime, intent, context, attempt, delivery }, socket)
  }

  let accepted = false
  try {
    const delivery = await lifetime.run(exchange)
    lifetime.check()
    accepted = intent.accept(delivery.opened)
    if (!accepted) return { kind: 'rejected' }
    void acknowledge(lifetime, intent, delivery)
    return { kind: 'accepted' }
  } catch (error) {
    return failure(intent, phase, error)
  } finally {
    if (!accepted) {
      lifetime.close()
      intent.cancel()
    }
  }
}
