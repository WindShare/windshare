import { inspect } from 'node:util'
import { beforeAll, describe, expect, it, vi } from 'vitest'

import { concatBytes } from '../../src/crypto/bytes'
import {
  cloneSuite02Capability, parseSuite02CapabilityLink, SUITE02_KEY_BYTES, SUITE02_SHARE_ID_BYTES,
  type Suite02CapabilityLink,
} from '../../src/crypto/suite02-link'
import { MAX_PORTABLE_CAPABILITY_BYTES } from '../../src/crypto/suite02-portable'
import { PairingCode } from '../../src/pairing/code'
import { pairingContext } from '../../src/pairing/context'
import { deliveryReceiver } from '../../src/pairing/delivery'
import type { OpenedDelivery } from '../../src/pairing/receipt'
import { startExchange } from '../../src/pairing/spake2/exchange'
import { SharedKey } from '../../src/pairing/spake2/shared-key'
import {
  expectedKe, expectedReceipt, expectedRequest, pointB, portable, proofB, receiptKey, recovery as recoveryKey,
  scalar, seal, sealed, senderRecoveryRequest, vector, x,
} from './pairing-fixtures'

const payload = concatBytes([proofB, sealed])
const overhead = proofB.length + 12 + 16
const maximum = overhead + MAX_PORTABLE_CAPABILITY_BYTES
let aad: Uint8Array<ArrayBuffer>

beforeAll(async () => {
  const code = new PairingCode(String(vector.code))
  aad = (await pairingContext(String(vector.service), code.slot())).confirmationAAD
})

async function receiver(randomScalar = x) {
  const { receiver } = await startExchange(scalar(), aad, randomScalar)
  const { pending } = await receiver.initiate(pointB)
  return deliveryReceiver(pending, new AbortController().signal, crypto)
}

function flip(input: Uint8Array, offset: number) {
  const bytes = input.slice()
  bytes[offset] = bytes[offset]! ^ 1
  return bytes
}

function expectPrivate(handle: object) {
  expect(JSON.stringify(handle)).toBe('{}')
  expect(inspect(handle)).not.toMatch(/Uint8Array|ArrayBuffer|CryptoKey/u)
}

function acceptDelivery(delivery: OpenedDelivery) {
  let retained!: Suite02CapabilityLink
  expect(delivery.accept(capability => {
    retained = capability
    return true
  })).toBe(true)
  return retained
}

describe('WSP4 delivery', () => {
  it('opens Go’s known answer from a borrowed frame and hands off one independent capability', async () => {
    const attempt = await receiver()
    expectPrivate(attempt)
    const buffer = new Uint8Array(payload.length + 2)
    buffer.set(payload, 1)
    const opening = attempt.open(buffer.subarray(1, -1))
    buffer.fill(0)
    await expect(attempt.open(new Uint8Array())).rejects.toThrow()
    await expect(attempt.beginRecovery(proofB)).rejects.toThrow()
    const delivery = await opening
    expectPrivate(delivery)
    attempt.destroy()
    const retained = acceptDelivery(delivery)
    expect(() => delivery.accept(() => true)).toThrow()
    expect(await delivery.receipt()).toEqual(expectedReceipt)
    delivery.destroy()
    const join = cloneSuite02Capability(retained)
    join.readSecret.fill(0)
    join.pkHash.fill(0)
    expect(retained).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })

  it('recovers Go’s WSP4 after losing the original, a request and a retransmission', async () => {
    const attempt = await receiver()
    const proof = proofB.slice()
    const verifying = attempt.beginRecovery(proof)
    proof.fill(0)
    const recovery = await verifying
    expectPrivate(recovery)
    attempt.destroy()
    await expect(attempt.open(payload)).rejects.toThrow()
    const lost = await recovery.request()
    expect(lost).toEqual(expectedRequest)
    lost.fill(0)
    expect(await recovery.request()).toEqual(senderRecoveryRequest(expectedKe, proofB, 2))
    expect(await recovery.request()).toEqual(senderRecoveryRequest(expectedKe, proofB, 3))
    const replay = payload.slice()
    const opening = recovery.open(replay)
    replay.fill(0)
    await expect(recovery.open(payload)).rejects.toThrow()
    await expect(recovery.request()).rejects.toThrow()
    const delivery = await opening
    recovery.destroy()
    await expect(delivery.receipt()).rejects.toThrow()
    expect(acceptDelivery(delivery)).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
    expect(() => delivery.accept(() => true)).toThrow()
    expect(await delivery.receipt()).toEqual(expectedReceipt)
    expect(await delivery.replayReceipt(payload)).toEqual(expectedReceipt)
    await expect(delivery.replayReceipt(flip(payload, 0))).rejects.toThrow()
    delivery.destroy()
  })

  it('rejects another session’s proof and ciphertext, together or separately', async () => {
    const other = await receiver(() => flip(x(), 0))
    await expect(other.open(payload)).rejects.toThrow()
    const wrongProof = await receiver()
    await expect(wrongProof.beginRecovery(flip(proofB, 0))).rejects.toThrow()
    await expect(wrongProof.beginRecovery(proofB)).rejects.toThrow()
    const recovery = await (await receiver()).beginRecovery(proofB)
    const otherFrame = seal(flip(expectedKe, 0), proofB, portable('implicit-origin').bytes)
    await expect(recovery.open(otherFrame)).rejects.toThrow()
    await expect(recovery.open(payload)).rejects.toThrow()
  })

  it.each([
    ['proof', flip(payload, 0)],
    ['nonce', flip(payload, proofB.length)],
    ['ciphertext', flip(payload, proofB.length + 12)],
    ['tag', flip(payload, payload.length - 1)],
    ['truncated', payload.slice(0, -1)],
    ['extended', concatBytes([payload, Uint8Array.of(0)])],
    ['authenticated unknown suite', seal(expectedKe, proofB, flip(portable('implicit-origin').bytes, 1))],
    ['authenticated foreign ID', seal(expectedKe, proofB, flip(portable('implicit-origin').bytes, 1 + SUITE02_KEY_BYTES))],
  ] as const)('consumes the attempt on invalid %s', async (_, frame) => {
    const attempt = await receiver()
    await expect(attempt.open(frame)).rejects.toThrow(/^Invalid pairing delivery$/u)
    await expect(attempt.open(payload)).rejects.toThrow()
  })

  it('accepts the maximum portable payload and preserves the full route', async () => {
    const link = portable('relay-query')
    const plain = new Uint8Array(MAX_PORTABLE_CAPABILITY_BYTES).fill(0x61)
    plain.set(link.bytes)
    const lengthOffset = 1 + SUITE02_KEY_BYTES + SUITE02_SHARE_ID_BYTES + 2
    new DataView(plain.buffer).setUint16(lengthOffset, plain.length - lengthOffset - 2)
    const frame = seal(expectedKe, proofB, plain)
    expect(frame).toHaveLength(maximum)
    const delivery = await (await receiver()).open(frame)
    const { relays } = await parseSuite02CapabilityLink(link.url)
    expect(acceptDelivery(delivery).relays).toEqual([relays[0] + 'a'.repeat(plain.length - link.bytes.length)])
    delivery.destroy()
  })
})

// Hold references to the actual WebCrypto buffers so cleanup is observable
// without exporting keys or adding test-only accessors to the protocol.
function observe(after?: (operation: string) => void) {
  const controller = new AbortController()
  const ke = expectedKe.slice()
  const pending = { confirm: vi.fn(async () => new SharedKey(ke)), destroy: vi.fn() }
  const captured = new Map<string, Uint8Array>()
  const subtle = new Proxy(crypto.subtle, {
    get(target, property) {
      const method = Reflect.get(target, property, target).bind(target)
      return async (...args: unknown[]) => {
        const result = await method(...args)
        if (property === 'deriveBits' || property === 'decrypt' || property === 'sign') {
          captured.set(property, new Uint8Array(result))
        }
        after?.(String(property))
        return result
      }
    },
  })
  const attempt = deliveryReceiver(pending, controller.signal, { subtle })
  return { attempt, controller, ke, pending, captured }
}

function expectCleared(bytes: Uint8Array) {
  expect(bytes).toEqual(new Uint8Array(bytes.length))
}

describe('WSP4 recovery requests', () => {
  it('reserves distinct counters before concurrent signatures and erases temporary tags', async () => {
    const { attempt, captured, pending } = observe()
    const recovery = await attempt.beginRecovery(proofB)
    const requests = await Promise.all([recovery.request(), recovery.request()])
    expect(requests).toEqual([expectedRequest, senderRecoveryRequest(expectedKe, proofB, 2)])
    expectCleared(captured.get('sign')!)
    expect(pending.confirm).toHaveBeenCalledOnce()
    recovery.destroy()
    expectCleared(captured.get('deriveBits')!)
  })

  it.each(['importKey', 'sign'])('cancels recovery during %s without releasing a request', async operation => {
    const reason = new Error('pickup cancelled')
    let requesting = false
    const { attempt, captured, controller } = observe(step => {
      if (requesting && step === operation) controller.abort(reason)
    })
    const recovery = await attempt.beginRecovery(proofB)
    requesting = true
    await expect(recovery.request()).rejects.toBe(reason)
    await expect(recovery.open(payload)).rejects.toBe(reason)
    expectCleared(captured.get('deriveBits')!)
    if (operation === 'sign') expectCleared(captured.get('sign')!)
    else expect(captured.has('sign')).toBe(false)
  })

  it('lets a delayed original win against an in-flight signature without losing the handoff', async () => {
    let opening: Promise<OpenedDelivery> | undefined
    const { attempt, captured } = observe(step => {
      if (step === 'sign') opening ??= recovery.open(payload)
    })
    const recovery = await attempt.beginRecovery(proofB)
    await expect(recovery.request()).rejects.toThrow(/consumed/u)
    expectCleared(captured.get('sign')!)
    expectCleared(captured.get('deriveBits')!.subarray(-recoveryKey.length))
    const delivery = await opening!
    recovery.destroy()
    expect(acceptDelivery(delivery)).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
    expect(await delivery.receipt()).toEqual(expectedReceipt)
    expectCleared(captured.get('deriveBits')!)
    delivery.destroy()
  })

  it('keeps the original session and skips the reserved counter after provider failure', async () => {
    let failed = false
    const { attempt, pending } = observe(step => {
      if (step === 'sign' && !failed) {
        failed = true
        throw new Error('private provider details')
      }
    })
    const recovery = await attempt.beginRecovery(proofB)
    await expect(recovery.request()).rejects.toThrow(/^Pairing recovery unavailable$/u)
    expect(await recovery.request()).toEqual(senderRecoveryRequest(expectedKe, proofB, 2))
    const delivery = await recovery.open(payload)
    expect(pending.confirm).toHaveBeenCalledOnce()
    expect(delivery.accept(() => false)).toBe(false)
    await expect(delivery.receipt()).rejects.toThrow()
    await expect(recovery.request()).rejects.toThrow()
  })
})

describe('WSP5 receipt', () => {
  it('rejects adoption from an abort listener registered before the delivery', async () => {
    const controller = new AbortController()
    const pending = { confirm: async () => new SharedKey(expectedKe.slice()), destroy: vi.fn() }
    let adopted = false
    let failure: unknown
    controller.signal.addEventListener('abort', () => {
      try {
        delivery.accept(() => {
          adopted = true
          return true
        })
      } catch (error) {
        failure = error
      }
    })
    const delivery = await deliveryReceiver(pending, controller.signal, crypto).open(payload)
    controller.abort()
    expect(adopted).toBe(false)
    expect(failure).toBe(controller.signal.reason)
  })

  it.each(['refused', 'threw'])('does not acknowledge when the destination %s', async decision => {
    const { attempt, captured } = observe()
    const delivery = await attempt.open(payload)
    await expect(delivery.receipt()).rejects.toThrow()
    await expect(delivery.replayReceipt(payload)).rejects.toThrow()
    let rejected!: Suite02CapabilityLink
    const adopt = () => delivery.accept(value => {
      rejected = value
      if (decision === 'threw') throw new Error('destination closed')
      return false
    })
    if (decision === 'threw') expect(adopt).toThrow('destination closed')
    else expect(adopt()).toBe(false)
    expectCleared(rejected.readSecret)
    expectCleared(rejected.pkHash)
    expectCleared(rejected.shareIdRaw)
    expectCleared(captured.get('deriveBits')!)
    expect(() => delivery.accept(() => true)).toThrow()
    await expect(delivery.receipt()).rejects.toThrow()
    expect(captured.has('sign')).toBe(false)
  })

  it('signs once, replies to exact duplicates and isolates each outbound copy', async () => {
    let signatures = 0
    const { attempt, captured } = observe(step => { if (step === 'sign') signatures++ })
    const delivery = await attempt.open(payload)
    const retained = acceptDelivery(delivery)
    expect(signatures).toBe(0)
    for (const wrong of [payload.subarray(1), flip(payload, 0), flip(payload, proofB.length), flip(payload, payload.length - 1)]) {
      await expect(delivery.replayReceipt(wrong)).rejects.toThrow()
    }
    const [first, duplicate] = await Promise.all([delivery.receipt(), delivery.replayReceipt(payload)])
    expect(first).toEqual(expectedReceipt)
    first.fill(0)
    expect(duplicate).toEqual(expectedReceipt)
    expect(await delivery.replayReceipt(payload)).toEqual(expectedReceipt)
    expect(signatures).toBe(1)
    expectCleared(captured.get('deriveBits')!)
    expectPrivate(delivery)
    delivery.destroy()
    expectCleared(captured.get('sign')!)
    await expect(delivery.receipt()).rejects.toThrow()
    await expect(delivery.replayReceipt(payload)).rejects.toThrow()
    expect(retained).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })

  it('cannot reopen or revive an attempt cancelled during adoption', async () => {
    const { attempt, controller, captured } = observe()
    const delivery = await attempt.open(payload)
    let retained!: Suite02CapabilityLink
    expect(delivery.accept(value => {
      expect(() => delivery.accept(() => true)).toThrow()
      retained = value
      controller.abort()
      return true
    })).toBe(true)
    await expect(delivery.receipt()).rejects.toThrow()
    expectCleared(captured.get('deriveBits')!)
    expect(retained).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })

  it.each(['importKey', 'sign'])('discards a late result after abort during %s', async operation => {
    let signing = false
    const { attempt, controller, captured } = observe(step => {
      if (signing && step === operation) controller.abort()
    })
    const delivery = await attempt.open(payload)
    const retained = acceptDelivery(delivery)
    signing = true
    await expect(delivery.receipt()).rejects.toThrow()
    expectCleared(captured.get('deriveBits')!)
    if (operation === 'sign') expectCleared(captured.get('sign')!)
    else expect(captured.has('sign')).toBe(false)
    expect(retained).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })

  it('keeps the retry capability when signing fails and suppresses provider details', async () => {
    const { attempt, captured } = observe(step => {
      if (step === 'sign') throw new Error('provider details')
    })
    const delivery = await attempt.open(payload)
    const retained = acceptDelivery(delivery)
    await expect(delivery.receipt()).rejects.toThrow(/^Pairing receipt unavailable$/u)
    expectCleared(captured.get('deriveBits')!)
    expect(retained).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })
})

describe('delivery ownership', () => {
  it('disposes an already cancelled attempt before it can verify a proof', async () => {
    const controller = new AbortController()
    controller.abort()
    const pending = { confirm: vi.fn(), destroy: vi.fn() }
    const attempt = deliveryReceiver(pending, controller.signal, crypto)
    await expect(attempt.open(payload)).rejects.toBe(controller.signal.reason)
    expect(pending.confirm).not.toHaveBeenCalled()
    expect(pending.destroy).toHaveBeenCalledOnce()
  })

  it('lets only the current owner discard keys while waiting for retransmission', async () => {
    const { attempt, captured } = observe()
    const recovery = await attempt.beginRecovery(proofB)
    attempt.destroy()
    const material = captured.get('deriveBits')!
    expect(material.slice(-recoveryKey.length)).toEqual(recoveryKey)
    expect(captured.has('decrypt')).toBe(false)
    recovery.destroy()
    expectCleared(material)
    await expect(recovery.request()).rejects.toThrow()
    await expect(recovery.open(payload)).rejects.toThrow()
  })

  it('skips recovery key derivation for an intact WSP4', async () => {
    const { attempt, captured, ke } = observe()
    const delivery = await attempt.open(payload)
    expectCleared(ke)
    expectCleared(captured.get('decrypt')!)
    const material = captured.get('deriveBits')!
    expect(material).toEqual(concatBytes([new Uint8Array(32), receiptKey]))
    delivery.destroy()
    delivery.destroy()
    expectCleared(material)
    expect(() => delivery.accept(() => true)).toThrow()
  })

  it('checks both frame bounds before contacting the worker', async () => {
    for (const length of [0, proofB.length, overhead, maximum + 1]) {
      const { attempt, pending } = observe()
      await expect(attempt.open(new Uint8Array(length))).rejects.toThrow()
      expect(pending.confirm).not.toHaveBeenCalled()
      expect(pending.destroy).toHaveBeenCalledOnce()
      await expect(attempt.open(payload)).rejects.toThrow()
    }
    for (const length of [0, proofB.length - 1, proofB.length + 1]) {
      const { attempt, pending } = observe()
      await expect(attempt.beginRecovery(new Uint8Array(length))).rejects.toThrow()
      expect(pending.confirm).not.toHaveBeenCalled()
      expect(pending.destroy).toHaveBeenCalledOnce()
    }
  })

  it.each([
    ['truncated', new Uint8Array(overhead)], ['oversized', new Uint8Array(maximum + 1)],
    ['changed proof', flip(payload, 0)], ['missing proof', sealed],
  ] as const)('retires recovery before decryption on invalid WSP4 (%s)', async (_, invalid) => {
    const { attempt, captured } = observe()
    const recovery = await attempt.beginRecovery(proofB)
    await expect(recovery.open(invalid)).rejects.toThrow()
    expect(captured.has('decrypt')).toBe(false)
    expectCleared(captured.get('deriveBits')!)
    await expect(recovery.open(payload)).rejects.toThrow()
    await expect(recovery.request()).rejects.toThrow()
  })

  it.each(['importKey', 'deriveBits', 'decrypt', 'digest'])('discards results on abort during %s', async operation => {
    const reason = new Error('cancelled')
    const { attempt, controller, captured, ke } = observe(step => {
      if (step === operation) controller.abort(reason)
    })
    await expect(attempt.open(payload)).rejects.toBe(reason)
    expectCleared(ke)
    for (const bytes of captured.values()) expectCleared(bytes)
    await expect(attempt.open(payload)).rejects.toBe(controller.signal.reason)
  })

  it('destroys a late worker result and cancels an in-flight decryption on explicit disposal', async () => {
    const early = observe()
    const opening = early.attempt.open(payload)
    early.attempt.destroy()
    await expect(opening).rejects.toThrow()
    expectCleared(early.ke)
    const late = observe(step => {
      if (step === 'decrypt') late.attempt.destroy()
    })
    await expect(late.attempt.open(payload)).rejects.toThrow()
    for (const bytes of late.captured.values()) expectCleared(bytes)
  })

  it('releases rejected plaintext and keys without forwarding provider diagnostics', async () => {
    const { attempt, captured } = observe(step => {
      if (step === 'digest') throw new Error('secret material')
    })
    await expect(attempt.open(payload)).rejects.toThrow(/^Invalid pairing delivery$/u)
    expectCleared(captured.get('deriveBits')!)
    expectCleared(captured.get('decrypt')!)
  })

  it('aborts unclaimed deliveries but leaves handed-off authority usable', async () => {
    const first = observe()
    const unclaimed = await first.attempt.open(payload)
    first.controller.abort()
    expect(() => unclaimed.accept(() => true)).toThrow()
    expectCleared(first.captured.get('deriveBits')!)
    const second = observe()
    const claimed = await second.attempt.open(payload)
    const capability = acceptDelivery(claimed)
    second.controller.abort()
    expectCleared(second.captured.get('deriveBits')!)
    expect(capability).toEqual(await parseSuite02CapabilityLink(portable('implicit-origin').url))
  })
})
