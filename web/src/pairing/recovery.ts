import { concatBytes, encodeUint32 } from '../crypto/bytes'
import { RECOVERY_DOMAIN } from './context'
import type { OpenedDelivery } from './receipt'

type Bytes = Uint8Array<ArrayBuffer>
const DOMAIN = new TextEncoder().encode(RECOVERY_DOMAIN)
const MAX_COUNTER = 0xffff_ffff

export interface DeliveryRecovery {
  request(): Promise<Bytes>
  // The initial WSP4 can still arrive while a request is being signed.
  open(payload: Uint8Array): Promise<OpenedDelivery>
  destroy(): void
}

export function recoveryRequester(
  rawKey: Bytes, proof: Bytes, subtle: SubtleCrypto, assertWaiting: () => void,
): DeliveryRecovery['request'] {
  let issued = 0

  return async function request() {
    assertWaiting()
    if (issued === MAX_COUNTER) throw new Error('Pairing recovery counter exhausted')
    // Reserve before yielding. The sender permits gaps after a lost request
    // or a failed signature, but must never see a reused counter.
    const counter = encodeUint32(++issued)
    let tag: Bytes | undefined
    try {
      const key = await subtle.importKey('raw', rawKey, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
      assertWaiting()
      tag = new Uint8Array(await subtle.sign('HMAC', key, concatBytes([DOMAIN, proof, counter])))
      assertWaiting()
      return concatBytes([counter, tag])
    } catch {
      // A late failure has no authority to close an already opened delivery.
      assertWaiting()
      throw new Error('Pairing recovery unavailable')
    } finally {
      tag?.fill(0)
    }
  }
}
