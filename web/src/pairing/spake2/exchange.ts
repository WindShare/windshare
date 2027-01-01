import sodium from 'libsodium-wrappers-sumo'

import { RECEIVER_IDENTITY, SENDER_IDENTITY } from '../context'
import { initiate, type Pending } from './confirmation'
import { PeerPoint } from './point'
import { POINT_BYTES, SCALAR_BYTES } from './suite'
import { Transcript } from './transcript'

// RFC 9382 §6 compressed edwards25519 elements, with the receiver in role A.
const M = 'd048032c6ea0b6d697ddc2e86bda85a33adac920f1bf18e1b0c6d166a5cecdaf'
const N = 'd3bfb518f44f3430f29d0c92af503865a1ed3281dc69b35dd868ba85f886c4ab'
const IDENTITY = new Uint8Array(POINT_BYTES)
IDENTITY[0] = 1
const COFACTOR = new Uint8Array(SCALAR_BYTES)
COFACTOR[0] = 8
const encoder = new TextEncoder()
const identityA = encoder.encode(RECEIVER_IDENTITY)
const identityB = encoder.encode(SENDER_IDENTITY)

export interface Receiver {
  initiate(pB: Uint8Array): Promise<{ cA: Uint8Array<ArrayBuffer>, pending: Pending }>
  destroy(): void
}

function generate(w: Uint8Array, randomScalar: () => Uint8Array) {
  const mask = sodium.crypto_scalarmult_ed25519_noclamp(w, sodium.from_hex(M))
  try {
    for (;;) {
      const x = randomScalar()
      let base: Uint8Array | undefined
      try {
        base = sodium.crypto_scalarmult_ed25519_base_noclamp(x)
        const pA = sodium.crypto_core_ed25519_add(base, mask)
        // The same non-identity wire profile applies to both peers.
        if (!sodium.memcmp(pA, IDENTITY)) return { pA, x }
      } catch (error) {
        x.fill(0)
        throw error
      } finally {
        base?.fill(0)
      }
      x.fill(0)
    }
  } finally {
    mask.fill(0)
  }
}

function sharedPoint(pB: PeerPoint, x: Uint8Array, w: Uint8Array) {
  // Distribute [8x] over (pB - [w]N). Sodium rejects identity inputs to
  // scalar multiplication, which would otherwise disclose a password-
  // dependent failure before confirmation. Both factors here are nonzero.
  const hx = sodium.crypto_core_ed25519_scalar_mul(COFACTOR, x)
  let hxw: Uint8Array | undefined
  let peer: Uint8Array | undefined
  let mask: Uint8Array | undefined
  try {
    hxw = sodium.crypto_core_ed25519_scalar_mul(hx, w)
    peer = sodium.crypto_scalarmult_ed25519_noclamp(hx, pB.bytes())
    mask = sodium.crypto_scalarmult_ed25519_noclamp(hxw, sodium.from_hex(N))
    return sodium.crypto_core_ed25519_sub(peer, mask)
  } finally {
    hx.fill(0)
    hxw?.fill(0)
    peer?.fill(0)
    mask?.fill(0)
  }
}

function requireNonIdentity(pending: Pending, isIdentity: boolean): Pending {
  return {
    destroy: pending.destroy,
    async confirm(cB) {
      const key = await pending.confirm(cB)
      if (isIdentity) {
        key.destroy()
        throw new Error('SPAKE2 key confirmation failed')
      }
      return key
    },
  }
}

function transcriptFor(w: Uint8Array, x: Uint8Array, pA: Uint8Array, peer: PeerPoint) {
  const shared = sharedPoint(peer, x, w)
  try {
    const transcript = new Transcript(
      { identity: identityA, publicPoint: pA },
      { identity: identityB, publicPoint: peer.bytes() },
      // Only the transcript encodes the scalar as a fixed-width big-endian integer.
      shared, w.reverse(),
    )
    return { transcript, isIdentity: sodium.memcmp(shared, IDENTITY) }
  } finally {
    shared.fill(0)
    w.fill(0)
    x.fill(0)
  }
}

function receiverFor(w: Uint8Array, x: Uint8Array, pA: Uint8Array, aad: Uint8Array): Receiver {
  let phase: 'ready' | 'initiating' | 'closed' = 'ready'
  const active = () => phase === 'initiating'
  function destroy() {
    phase = 'closed'
    w.fill(0)
    x.fill(0)
  }
  return {
    destroy,
    async initiate(pB) {
      if (phase !== 'ready') throw new Error('SPAKE2 exchange already consumed')
      phase = 'initiating'
      try {
        const peer = await PeerPoint.decode(pB)
        if (!active()) throw new Error('SPAKE2 exchange cancelled')
        const { transcript, isIdentity } = transcriptFor(w, x, pA, peer)
        const { cA, pending } = await initiate(transcript, aad)
        if (!active()) {
          pending.destroy()
          throw new Error('SPAKE2 exchange cancelled')
        }
        return { cA, pending: requireNonIdentity(pending, isIdentity) }
      } finally {
        destroy()
      }
    },
  }
}

// Takes ownership of the derived scalar. The public point returned to the
// transport can be transferred or overwritten before the peer responds.
export async function startExchange(
  w: Uint8Array, aad: Uint8Array, randomScalar = () => sodium.crypto_core_ed25519_scalar_random(),
): Promise<{ pA: Uint8Array<ArrayBuffer>, receiver: Receiver }> {
  const binding = new Uint8Array(aad)
  try {
    await sodium.ready
    const { pA, x } = generate(w, randomScalar)
    return { pA: new Uint8Array(pA), receiver: receiverFor(w, x, pA, binding) }
  } catch (error) {
    w.fill(0)
    throw error
  }
}
