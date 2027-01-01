import { concatBytes, equalBytes } from '../crypto/bytes'
import type { Suite02CapabilityLink } from '../crypto/suite02-link'
import { RECEIPT_DOMAIN } from './context'

type Bytes = Uint8Array<ArrayBuffer>
const DOMAIN = new TextEncoder().encode(RECEIPT_DOMAIN)

export interface OpenedDelivery {
  // Return true only after retaining authority for independent JOIN retries.
  // JOIN need not wait for receipt generation or transport.
  accept(adopt: (capability: Suite02CapabilityLink) => boolean): boolean
  receipt(): Promise<Bytes>
  replayReceipt(payload: Uint8Array): Promise<Bytes>
  destroy(): void
}

function discard(capability: Suite02CapabilityLink) {
  capability.readSecret.fill(0)
  capability.pkHash.fill(0)
  capability.shareIdRaw.fill(0)
}

function unavailable() {
  return new Error('Pairing receipt unavailable')
}

export function deliveryHandoff(
  capability: Suite02CapabilityLink, receiptKey: Bytes, proof: Bytes, sealed: Bytes,
  subtle: SubtleCrypto, close: () => void,
): OpenedDelivery {
  let state: Suite02CapabilityLink | 'adopting' | 'accepted' | 'closed' = capability
  let signing: Promise<void> | undefined
  let tag: Bytes | undefined

  function destroy() {
    if (typeof state !== 'string') discard(state)
    state = 'closed'
    receiptKey.fill(0)
    proof.fill(0)
    sealed.fill(0)
    tag?.fill(0)
    tag = undefined
  }

  function accept(adopt: (value: Suite02CapabilityLink) => boolean) {
    if (typeof state === 'string') throw new Error('Pairing capability already consumed')
    const offered = state
    // A synchronous rejection or exception must erase the offer. An abort
    // inside the callback can close the attempt without revoking a true result.
    state = 'adopting'
    let accepted = false
    try {
      accepted = adopt(offered) === true
      if (accepted && state === 'adopting') state = 'accepted'
      return accepted
    } finally {
      if (!accepted) {
        discard(offered)
        close()
      }
    }
  }

  async function sign() {
    try {
      const key = await subtle.importKey('raw', receiptKey, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
      receiptKey.fill(0)
      if (state !== 'accepted') throw unavailable()
      // The recovery path receives cB and the envelope separately. Both
      // paths authenticate the same bytes, with no transport-supplied ID.
      const result = new Uint8Array(await subtle.sign('HMAC', key, concatBytes([DOMAIN, proof, sealed])))
      if (state !== 'accepted') {
        result.fill(0)
        throw unavailable()
      }
      tag = result
    } catch {
      close()
      throw unavailable()
    }
  }

  async function receipt() {
    if (state !== 'accepted') throw unavailable()
    signing ??= sign()
    await signing
    if (!tag) throw unavailable()
    return tag.slice()
  }

  return {
    accept, receipt, destroy,
    async replayReceipt(payload) {
      if (payload.byteLength !== proof.length + sealed.length ||
          !equalBytes(proof, payload.subarray(0, proof.length)) ||
          !equalBytes(sealed, payload.subarray(proof.length))) throw unavailable()
      return receipt()
    },
  }
}
