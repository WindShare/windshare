import { copyBytes, equalBytes } from '../crypto/bytes'
import { decodePortableCapability, MAX_PORTABLE_CAPABILITY_BYTES } from '../crypto/suite02-portable'
import { AES_256_KEY_BYTES, type CryptoRuntime } from '../crypto/webcrypto'
import { DELIVERY_DOMAIN } from './context'
import { deliveryHandoff, type OpenedDelivery } from './receipt'
import { type DeliveryRecovery, recoveryRequester } from './recovery'
import type { Pending, SharedKey } from './spake2/confirmation'
import { HASH_BYTES } from './spake2/suite'

type Bytes = Uint8Array<ArrayBuffer>
const INFO = new TextEncoder().encode(DELIVERY_DOMAIN)
const NONCE_BYTES = 12
const TAG_BYTES = 16
const DELIVERY_OVERHEAD = HASH_BYTES + NONCE_BYTES + TAG_BYTES
export const MAX_DELIVERY_BYTES = DELIVERY_OVERHEAD + MAX_PORTABLE_CAPABILITY_BYTES

export function validDeliverySize(size: number) {
  return size > DELIVERY_OVERHEAD && size <= MAX_DELIVERY_BYTES
}

const RECEIPT_END = AES_256_KEY_BYTES + HASH_BYTES
const RECOVERY_END = RECEIPT_END + HASH_BYTES

export interface DeliveryReceiver {
  open(payload: Uint8Array): Promise<OpenedDelivery>
  beginRecovery(cB: Uint8Array): Promise<DeliveryRecovery>
  destroy(): void
}

function invalidDelivery() {
  return new Error('Invalid pairing delivery')
}

function snapshotPayload(input: Uint8Array): Bytes {
  if (!validDeliverySize(input.byteLength)) {
    throw invalidDelivery()
  }
  // The worker and WebCrypto outlive the transport's borrowed frame.
  return copyBytes(input)
}

function importSharedKey(shared: SharedKey, subtle: SubtleCrypto) {
  const ke = shared.takeBytes()
  try {
    // WebCrypto snapshots raw inputs at call time, even if cancellation
    // leaves the native import running after this attempt has closed.
    return subtle.importKey('raw', ke, 'HKDF', false, ['deriveBits'])
  } finally {
    ke.fill(0)
  }
}

// Use the verified proof for both HKDF and GCM. A recovery transport cannot
// substitute a second binding after the worker releases Ke.
async function deriveKeys(shared: SharedKey, proof: Bytes, subtle: SubtleCrypto, purpose: 'delivery' | 'recovery') {
  const base = await importSharedKey(shared, subtle)
  // HKDF prefixes are identical. An intact frame never needs the final block.
  const length = purpose === 'delivery' ? RECEIPT_END : RECOVERY_END
  const bits = await subtle.deriveBits(
    { name: 'HKDF', hash: 'SHA-256', salt: proof, info: INFO }, base, length * 8,
  )
  const material = new Uint8Array(bits)
  return {
    aes: material.subarray(0, AES_256_KEY_BYTES),
    receipt: material.subarray(AES_256_KEY_BYTES, RECEIPT_END),
    recovery: material.subarray(RECEIPT_END),
    destroy() {
      material.fill(0)
      proof.fill(0)
    },
  }
}

type DeliveryKeys = Awaited<ReturnType<typeof deriveKeys>>

async function decrypt(keys: DeliveryKeys, payload: Bytes, runtime: CryptoRuntime) {
  const { subtle } = runtime
  const proof = payload.subarray(0, HASH_BYTES)
  const sealed = payload.subarray(HASH_BYTES)
  const key = await subtle.importKey('raw', keys.aes, 'AES-GCM', false, ['decrypt'])
  keys.aes.fill(0)
  const plain = new Uint8Array(await subtle.decrypt({
    name: 'AES-GCM', iv: sealed.subarray(0, NONCE_BYTES), additionalData: proof, tagLength: TAG_BYTES * 8,
  }, key, sealed.subarray(NONCE_BYTES)))
  try {
    // The decoder takes its own copies before hashing the sender identity.
    return decodePortableCapability(plain, runtime)
  } finally {
    plain.fill(0)
  }
}

interface Disposable {
  destroy(): void
}

// Ownership moves from the worker to the delivery keys, then to the unclaimed
// capability. Cancellation must also dispose results that arrive after close.
export function deliveryReceiver(
  pending: Pending, signal: AbortSignal, runtime: CryptoRuntime,
): DeliveryReceiver {
  let held: Disposable | undefined = pending

  function close() {
    signal.removeEventListener('abort', close)
    const current = held
    held = undefined
    current?.destroy()
  }

  function retain<T extends Disposable>(next: T): T {
    if (!held) {
      next.destroy()
      throw invalidDelivery()
    }
    held = next
    return next
  }

  // A duplicate cannot cancel the first call. After a successful handoff
  // even explicit destruction by the old owner must leave its successor alone.
  function step() {
    let phase: 'ready' | 'busy' | 'moved' = 'ready'
    function assertReady() {
      signal.throwIfAborted()
      if (!held || phase !== 'ready') throw new Error('Pairing delivery already consumed')
    }
    return {
      assertReady,
      destroy() {
        if (phase !== 'moved') close()
      },
      async consume<T>(operation: () => Promise<T>): Promise<T> {
        assertReady()
        phase = 'busy'
        try {
          const result = await operation()
          if (!held) throw invalidDelivery()
          phase = 'moved'
          return result
        } catch {
          close()
          signal.throwIfAborted()
          throw invalidDelivery()
        }
      },
    }
  }

  async function verify(proof: Bytes, purpose: 'delivery' | 'recovery') {
    const shared = retain(await pending.confirm(proof))
    return retain(await deriveKeys(shared, proof, runtime.subtle, purpose))
  }

  async function openVerified(keys: DeliveryKeys, payload: Bytes): Promise<OpenedDelivery> {
    if (!held) throw invalidDelivery()
    const capability = await decrypt(keys, payload, runtime)
    const handoff = retain(deliveryHandoff(
      capability, keys.receipt, payload, runtime.subtle, close,
    ))
    return {
      ...handoff,
      accept(adopt) {
        // Earlier abort listeners can re-enter before close runs.
        signal.throwIfAborted()
        return handoff.accept(adopt)
      },
      destroy: close,
    }
  }

  async function beginRecovery(cB: Uint8Array): Promise<DeliveryRecovery> {
    if (cB.byteLength !== HASH_BYTES) throw invalidDelivery()
    const proof = copyBytes(cB)
    const keys = await verify(proof, 'recovery')
    const recovery = step()
    return {
      destroy: recovery.destroy,
      request: recoveryRequester(keys.recovery, proof, runtime.subtle, recovery.assertReady),
      open: input => recovery.consume(() => {
        const payload = snapshotPayload(input)
        if (!equalBytes(proof, payload.subarray(0, HASH_BYTES))) throw invalidDelivery()
        proof.fill(0)
        keys.recovery.fill(0)
        return openVerified(keys, payload)
      }),
    }
  }

  if (signal.aborted) close()
  else signal.addEventListener('abort', close)

  const initial = step()
  return {
    destroy: initial.destroy,
    open: input => initial.consume(async () => {
      const payload = snapshotPayload(input)
      const keys = await verify(payload.subarray(0, HASH_BYTES), 'delivery')
      return openVerified(keys, payload)
    }),
    beginRecovery: cB => initial.consume(() => beginRecovery(cB)),
  }
}
