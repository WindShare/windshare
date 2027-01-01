import { concatBytes, copyBytes } from '../crypto/bytes'
import { assertPairingSlot, type PairingSlot } from './code'
import { MAX_DELIVERY_BYTES, validDeliverySize } from './delivery'
import { HASH_BYTES, POINT_BYTES } from './spake2/suite'

const VERSION = 1
const HEADER_BYTES = 2
const ATTEMPT_BYTES = 16
const COUNTER_BYTES = 4
export const MAX_JOIN_EVENT = HEADER_BYTES + MAX_DELIVERY_BYTES

const JOIN = 0x81
const REJOIN = 0x82
const PROVE = 0x83
const RECOVER = 0x84
const ACKNOWLEDGE = 0x85
const ANSWERED = 0xc1
const DELIVERED = 0xc2
const RECOVERY_PROOF = 0xc3
const REFUSED = 0xc4
const REFUSALS = ['unavailable', 'busy', 'rateLimited'] as const

type Bytes = Uint8Array<ArrayBuffer>
declare const attemptID: unique symbol
export type AttemptID = Bytes & { readonly [attemptID]: true }

// One socket binds to one attempt. A reconnect asks for cB alone. It
// cannot start another authentication or directly release a delivery.
export type JoinCommand =
  | { kind: 'join', slot: PairingSlot, point: Uint8Array }
  | { kind: 'rejoin', slot: PairingSlot, attempt: AttemptID }
  | { kind: 'prove', proof: Uint8Array }
  | { kind: 'recover', request: Uint8Array }
  | { kind: 'acknowledge', receipt: Uint8Array }

export type JoinEvent =
  | { kind: 'answered', attempt: AttemptID, point: Bytes }
  | { kind: 'delivered', payload: Bytes }
  | { kind: 'recoveryProof', proof: Bytes }
  | { kind: 'refused', reason: typeof REFUSALS[number] }

function invalid(): never {
  throw new TypeError('Invalid pairing service frame')
}

function exact(bytes: Uint8Array, size: number): Uint8Array {
  if (!(bytes instanceof Uint8Array) || bytes.byteLength !== size) invalid()
  return bytes
}

function attempt(bytes: Uint8Array): AttemptID {
  if (!exact(bytes, ATTEMPT_BYTES).some(Boolean)) invalid()
  return copyBytes(bytes) as AttemptID
}

function slotBytes(slot: PairingSlot) {
  assertPairingSlot(slot)
  return new TextEncoder().encode(slot)
}

function frame(kind: number, ...body: Uint8Array[]) {
  return concatBytes([Uint8Array.of(VERSION, kind), ...body])
}

export function encodeJoinCommand(command: JoinCommand): Bytes {
  switch (command.kind) {
    case 'join':
      return frame(JOIN, slotBytes(command.slot), exact(command.point, POINT_BYTES))
    case 'rejoin':
      return frame(REJOIN, slotBytes(command.slot), attempt(command.attempt))
    case 'prove':
      return frame(PROVE, exact(command.proof, HASH_BYTES))
    case 'recover': {
      const request = exact(command.request, COUNTER_BYTES + HASH_BYTES)
      if (!request.subarray(0, COUNTER_BYTES).some(Boolean)) invalid()
      return frame(RECOVER, request)
    }
    case 'acknowledge':
      return frame(ACKNOWLEDGE, exact(command.receipt, HASH_BYTES))
  }
}

export function parseJoinEvent(data: Uint8Array): JoinEvent {
  if (!(data instanceof Uint8Array) || data.byteLength > MAX_JOIN_EVENT || data[0] !== VERSION) invalid()
  const body = data.subarray(HEADER_BYTES)
  switch (data[1]) {
    case ANSWERED:
      return {
        kind: 'answered',
        attempt: attempt(body.subarray(0, ATTEMPT_BYTES)),
        point: copyBytes(exact(body.subarray(ATTEMPT_BYTES), POINT_BYTES)),
      }
    case DELIVERED:
      if (!validDeliverySize(body.byteLength)) invalid()
      return { kind: 'delivered', payload: copyBytes(body) }
    case RECOVERY_PROOF:
      return { kind: 'recoveryProof', proof: copyBytes(exact(body, HASH_BYTES)) }
    case REFUSED: {
      const reason = REFUSALS[exact(body, 1)[0]! - 1]
      if (!reason) invalid()
      return { kind: 'refused', reason }
    }
    default:
      return invalid()
  }
}
