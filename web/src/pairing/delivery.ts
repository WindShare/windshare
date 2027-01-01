import { copyBytes } from '../crypto/bytes'
import type { Suite02CapabilityLink } from '../crypto/suite02-link'
import { decodePortableCapability, MAX_PORTABLE_CAPABILITY_BYTES } from '../crypto/suite02-portable'
import { AES_256_KEY_BYTES, type CryptoRuntime } from '../crypto/webcrypto'
import { DELIVERY_DOMAIN } from './context'
import type { Pending, SharedKey } from './spake2/confirmation'
import { HASH_BYTES } from './spake2/suite'

type Bytes = Uint8Array<ArrayBuffer>
const INFO = new TextEncoder().encode(DELIVERY_DOMAIN)
const NONCE_BYTES = 12
const TAG_BYTES = 16
const SEALED_OVERHEAD = NONCE_BYTES + TAG_BYTES
const RECEIPT_END = AES_256_KEY_BYTES + HASH_BYTES
const MATERIAL_BYTES = RECEIPT_END + HASH_BYTES

export interface DeliveryReceiver {
  open(payload: Uint8Array): Promise<OpenedDelivery>
  // Only recovery needs the sender proof before the encrypted body arrives.
  confirmSender(cB: Uint8Array): Promise<ConfirmedDelivery>
  destroy(): void
}

export interface ConfirmedDelivery {
  openSealed(sealed: Uint8Array): Promise<OpenedDelivery>
  destroy(): void
}

export interface OpenedDelivery {
  takeCapability(): Suite02CapabilityLink
  destroy(): void
}

function invalidDelivery() {
  return new Error('Invalid pairing delivery')
}

function snapshotSealed(input: Uint8Array): Bytes {
  if (input.byteLength <= SEALED_OVERHEAD || input.byteLength > SEALED_OVERHEAD + MAX_PORTABLE_CAPABILITY_BYTES) {
    throw invalidDelivery()
  }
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
async function deriveKeys(shared: SharedKey, proof: Bytes, subtle: SubtleCrypto) {
  const base = await importSharedKey(shared, subtle)
  const bits = await subtle.deriveBits(
    { name: 'HKDF', hash: 'SHA-256', salt: proof, info: INFO }, base, MATERIAL_BYTES * 8,
  )
  const material = new Uint8Array(bits)
  return {
    aes: material.subarray(0, AES_256_KEY_BYTES),
    receipt: material.subarray(AES_256_KEY_BYTES, RECEIPT_END),
    recovery: material.subarray(RECEIPT_END),
    destroy() { material.fill(0) },
  }
}

interface VerifiedDelivery {
  readonly keys: Awaited<ReturnType<typeof deriveKeys>>
  readonly proof: Bytes
}

async function decrypt({ keys, proof }: VerifiedDelivery, sealed: Bytes, runtime: CryptoRuntime) {
  const { subtle } = runtime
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
    return {
      destroy() {
        if (phase !== 'moved') close()
      },
      async consume<T>(operation: () => Promise<T>): Promise<T> {
        signal.throwIfAborted()
        if (!held || phase !== 'ready') throw new Error('Pairing delivery already consumed')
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

  async function verify(cB: Uint8Array): Promise<VerifiedDelivery> {
    if (cB.byteLength !== HASH_BYTES) throw invalidDelivery()
    const proof = copyBytes(cB)
    const shared = retain(await pending.confirm(proof))
    const keys = retain(await deriveKeys(shared, proof, runtime.subtle))
    return { keys, proof }
  }

  async function openSealed(verified: VerifiedDelivery, sealed: Bytes): Promise<OpenedDelivery> {
    if (!held) throw invalidDelivery()
    let capability: Suite02CapabilityLink | undefined = await decrypt(verified, sealed, runtime)
    retain({
      destroy() {
        capability?.readSecret.fill(0)
        capability?.pkHash.fill(0)
        capability?.shareIdRaw.fill(0)
        capability = undefined
        verified.keys.destroy()
      },
    })
    return {
      destroy: close,
      // Only the application can decide whether it has accepted the authority.
      takeCapability() {
        signal.throwIfAborted()
        if (!capability) throw new Error('Pairing capability already consumed')
        const result = capability
        capability = undefined
        return result
      },
    }
  }

  async function confirmSender(cB: Uint8Array): Promise<ConfirmedDelivery> {
    const verified = await verify(cB)
    const recovery = step()
    return {
      destroy: recovery.destroy,
      openSealed: sealed => recovery.consume(() => openSealed(verified, snapshotSealed(sealed))),
    }
  }

  if (signal.aborted) close()
  else signal.addEventListener('abort', close)

  const initial = step()
  return {
    destroy: initial.destroy,
    open: payload => initial.consume(async () => {
      // The transport may immediately reuse its buffer while cB is in the worker.
      const sealed = snapshotSealed(payload.subarray(HASH_BYTES))
      return openSealed(await verify(payload.subarray(0, HASH_BYTES)), sealed)
    }),
    confirmSender: cB => initial.consume(() => confirmSender(cB)),
  }
}
