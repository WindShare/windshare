import { concatBytes, copyBytes } from '../../crypto/bytes'
import { type CryptoRuntime, defaultCryptoRuntime } from '../../crypto/webcrypto'
import type { Transcript } from './transcript'

const HASH = 'SHA-256'
const HASH_BYTES = 32
const KEY_BYTES = HASH_BYTES / 2
const CONFIRMATION_LABEL = new TextEncoder().encode('ConfirmationKeys')
const FIRST_HKDF_BLOCK = Uint8Array.of(1)
// RFC 9382 §3.2 expresses the bound in bits.
const MAX_AAD_BYTES = (2 ** 16 - 128) / 8

class SharedKey {
  #ke: Uint8Array<ArrayBuffer> | undefined

  constructor(ke: Uint8Array<ArrayBuffer>) {
    this.#ke = ke
  }

  takeBytes(): Uint8Array<ArrayBuffer> {
    const ke = this.#ke
    this.#ke = undefined
    if (!ke) throw new Error('SPAKE2 shared key already consumed')
    return ke
  }

  destroy(): void {
    this.#ke?.fill(0)
    this.#ke = undefined
  }
}

export type { SharedKey }

async function derive(
  transcript: Transcript,
  aad: Uint8Array,
  subtle: SubtleCrypto,
) {
  const tt = transcript.takeBytes()
  let digest: Uint8Array<ArrayBuffer> | undefined
  try {
    if (aad.byteLength > MAX_AAD_BYTES) throw new RangeError('SPAKE2 associated data too long')
    // Snapshot AAD before the first await. HKDF info has no separator or length.
    const info = concatBytes([CONFIRMATION_LABEL, aad])
    digest = new Uint8Array(await subtle.digest(HASH, tt))
    const kc = await confirmationKeys(subtle, digest.subarray(KEY_BYTES), info)
    const ke = digest.slice(0, KEY_BYTES)
    return {
      tt, ke, kc,
      destroy() {
        ke.fill(0)
        kc.fill(0)
        tt.fill(0)
      },
    }
  } catch (error) {
    tt.fill(0)
    throw error
  } finally {
    digest?.fill(0)
  }
}

async function confirmationKeys(
  subtle: SubtleCrypto, ka: Uint8Array<ArrayBuffer>, info: Uint8Array<ArrayBuffer>,
) {
  // RFC 5869 §§2.2–2.3 with no salt and exactly one SHA-256 block. Using
  // WebCrypto HMAC avoids the 1024-byte HKDF info limit in some runtimes.
  const prk = await hmac(subtle, new Uint8Array(HASH_BYTES), ka)
  try {
    return await hmac(subtle, prk, concatBytes([info, FIRST_HKDF_BLOCK]))
  } finally {
    prk.fill(0)
  }
}

async function hmac(subtle: SubtleCrypto, rawKey: Uint8Array<ArrayBuffer>, data: Uint8Array<ArrayBuffer>) {
  const key = await subtle.importKey('raw', rawKey, { name: 'HMAC', hash: HASH }, false, ['sign'])
  return new Uint8Array(await subtle.sign('HMAC', key, data))
}

async function verify(
  subtle: SubtleCrypto, kc: Uint8Array<ArrayBuffer>, tt: Uint8Array<ArrayBuffer>, proof: Uint8Array<ArrayBuffer>,
) {
  const key = await subtle.importKey('raw', kc, { name: 'HMAC', hash: HASH }, false, ['verify'])
  if (!await subtle.verify('HMAC', key, proof, tt)) throw new Error('SPAKE2 key confirmation failed')
}

export interface Pending {
  confirm(cB: Uint8Array): Promise<SharedKey>
  destroy(): void
}

function pendingConfirmation(
  material: Awaited<ReturnType<typeof derive>>,
  subtle: SubtleCrypto,
): Pending {
  let phase: 'ready' | 'verifying' | 'closed' = 'ready'
  function destroy() {
    phase = 'closed'
    material.destroy()
  }
  function verifiedKey() {
    // Cancellation can race the WebCrypto operation after it has copied its inputs.
    if (phase !== 'verifying') throw new Error('SPAKE2 confirmation cancelled')
    return new SharedKey(material.ke.slice())
  }
  return {
    destroy,
    async confirm(cB) {
      if (phase !== 'ready') throw new Error('SPAKE2 confirmation already consumed')
      phase = 'verifying'
      try {
        if (cB.byteLength !== HASH_BYTES) throw new Error('SPAKE2 key confirmation failed')
        await verify(subtle, material.kc.subarray(KEY_BYTES), material.tt, copyBytes(cB))
        return verifiedKey()
      } finally {
        destroy()
      }
    },
  }
}

export async function initiate(
  transcript: Transcript,
  aad: Uint8Array,
  { subtle }: CryptoRuntime = defaultCryptoRuntime(),
): Promise<{ cA: Uint8Array<ArrayBuffer>, pending: Pending }> {
  const material = await derive(transcript, aad, subtle)
  try {
    const cA = await hmac(subtle, material.kc.subarray(0, KEY_BYTES), material.tt)
    material.kc.fill(0, 0, KEY_BYTES)
    return { cA, pending: pendingConfirmation(material, subtle) }
  } catch (error) {
    material.destroy()
    throw error
  }
}

export async function respond(
  transcript: Transcript,
  aad: Uint8Array,
  cA: Uint8Array,
  { subtle }: CryptoRuntime = defaultCryptoRuntime(),
) {
  if (cA.byteLength !== HASH_BYTES) {
    transcript.destroy()
    throw new Error('SPAKE2 key confirmation failed')
  }
  const proof = copyBytes(cA)
  const { tt, ke, kc, destroy } = await derive(transcript, aad, subtle)
  try {
    // Do not release B's response or the shared key until A authenticates.
    await verify(subtle, kc.subarray(0, KEY_BYTES), tt, proof)
    const cB = await hmac(subtle, kc.subarray(KEY_BYTES), tt)
    return { cB, key: new SharedKey(ke.slice()) }
  } finally {
    destroy()
  }
}
