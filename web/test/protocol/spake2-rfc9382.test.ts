import { inspect } from 'node:util'
import { describe, expect, it } from 'vitest'

import { initiate, respond } from '../../src/pairing/spake2/confirmation'
import { Transcript } from '../../src/pairing/spake2/transcript'
import { loadVectorFile, type VectorCase } from '../vectors'

interface RFCVector extends VectorCase {
  identityA: string
  identityB: string
  pA: string
  pB: string
  sharedPoint: string
  w: string
  tt: string
  ke: string
  ka: string
  cA: string
  cB: string
}

const file = loadVectorFile(new URL('../../../core/testvectors/spake2-rfc9382.json', import.meta.url))
const vectors = file.cases as RFCVector[]
const first = vectors[0]!
const empty = new Uint8Array()
const bytes = (hex: string) => Uint8Array.from(Buffer.from(hex, 'hex'))

function transcript(v: RFCVector = first) {
  const encoder = new TextEncoder()
  return new Transcript(
    { identity: encoder.encode(v.identityA), publicPoint: bytes(v.pA) },
    { identity: encoder.encode(v.identityB), publicPoint: bytes(v.pB) },
    bytes(v.sharedPoint), bytes(v.w),
  )
}

describe('RFC 9382 Appendix B', () => {
  it.each(vectors)('matches $name from TT through both confirmations', async v => {
    const tt = transcript(v).takeBytes()
    expect(tt).toEqual(bytes(v.tt))
    expect(new Uint8Array(await crypto.subtle.digest('SHA-256', tt))).toEqual(bytes(v.ke + v.ka))

    const a = transcript(v)
    const b = transcript(v)
    const { cA, pending } = await initiate(a, empty)
    expect(cA).toEqual(bytes(v.cA))
    const { cB, key } = await respond(b, empty, cA)
    expect(cB).toEqual(bytes(v.cB))
    const peer = await pending.confirm(cB)
    for (const shared of [key, peer]) {
      expect(shared.takeBytes()).toEqual(bytes(v.ke))
      expect(() => shared.takeBytes()).toThrow()
    }
    await expect(initiate(a, empty)).rejects.toThrow()
    await expect(respond(b, empty, cA)).rejects.toThrow()
    await expect(pending.confirm(cB)).rejects.toThrow()
  })

  it('snapshots binary AAD and confirmation bytes before WebCrypto yields', async () => {
    const aad = Uint8Array.of(0, 0xff, 0x80)
    const starting = initiate(transcript(), aad)
    aad.fill(0)
    const { cA, pending } = await starting
    // Independent node:crypto HKDF/HMAC fixture, using the first RFC transcript.
    expect(cA).toEqual(bytes('5d6e68de2a2a10a705d9a36173bcad75c56346a132c95407ae76e1db26683f84'))
    const responding = respond(transcript(), Uint8Array.of(0, 0xff, 0x80), cA)
    cA.fill(0)
    const { cB } = await responding
    expect(cB).toEqual(bytes('ac64576e1fd179d4b708512a563cb8d7bb25c641ece0f88cdeb3ee34c9be6785'))
    const confirming = pending.confirm(cB)
    cB.fill(0)
    expect((await confirming).takeBytes()).toEqual(bytes(first.ke))
  })
})

describe('SPAKE2 confirmation boundaries', () => {
  const a = bytes(first.cA)
  const b = bytes(first.cB)
  function tamper(input: Uint8Array) {
    const copy = input.slice()
    copy[0] = copy[0]! ^ 1
    return copy
  }

  it.each([
    ['missing', empty, empty, empty],
    ['truncated', empty, a.slice(1), b.slice(1)],
    ['extended', empty, Uint8Array.of(...a, 0), Uint8Array.of(...b, 0)],
    ['tampered', empty, tamper(a), tamper(b)],
    ['reflected', empty, b, a],
    ['mismatched AAD', Uint8Array.of(0), a, b],
  ] as const)('rejects %s and consumes the attempt', async (_name, aad, cA, cB) => {
    const tx = transcript()
    await expect(respond(tx, aad, cA)).rejects.toThrow()
    await expect(respond(tx, empty, a)).rejects.toThrow()
    const { pending } = await initiate(transcript(), aad)
    await expect(pending.confirm(cB)).rejects.toThrow()
    await expect(pending.confirm(b)).rejects.toThrow()
  })

  it('bounds AAD in bytes for both roles', async () => {
    const aad = new Uint8Array(8176)
    const { cA, pending } = await initiate(transcript(), aad)
    const { cB } = await respond(transcript(), aad, cA)
    expect((await pending.confirm(cB)).takeBytes()).toEqual(bytes(first.ke))
    const oversized = new Uint8Array(aad.length + 1)
    await expect(initiate(transcript(), oversized)).rejects.toThrow(RangeError)
    await expect(respond(transcript(), oversized, a)).rejects.toThrow(RangeError)
  })

  it('rejects proofs from a different transcript with the same concatenated identities', async () => {
    const other = { ...first, identityA: 'serverc', identityB: 'lient' }
    await expect(respond(transcript(other), empty, a)).rejects.toThrow()
    const { pending } = await initiate(transcript(other), empty)
    await expect(pending.confirm(b)).rejects.toThrow()
  })

  it('only releases one key for concurrent confirmations', async () => {
    const { pending } = await initiate(transcript(), empty)
    const firstCall = pending.confirm(b)
    await expect(pending.confirm(b)).rejects.toThrow()
    expect((await firstCall).takeBytes()).toEqual(bytes(first.ke))
  })

  it('honors cancellation even after WebCrypto accepted a valid proof', async () => {
    const subtle = new Proxy(crypto.subtle, {
      get(target, property) {
        if (property === 'verify') {
          return async (...args: Parameters<SubtleCrypto['verify']>) => {
            const accepted = await target.verify(...args)
            expect(accepted).toBe(true)
            pending.destroy()
            return accepted
          }
        }
        const method = Reflect.get(target, property, target)
        return method.bind(target)
      },
    })
    const { pending } = await initiate(transcript(), empty, { subtle })
    await expect(pending.confirm(b)).rejects.toThrow(/cancelled/u)
  })

  it('keeps transcript, pending state and key out of diagnostics', async () => {
    const tx = transcript()
    const { pending } = await initiate(transcript(), empty)
    const { key } = await respond(transcript(), empty, a)
    for (const state of [tx, pending, key]) {
      expect(JSON.stringify(state)).toBe('{}')
      expect(inspect(state)).not.toMatch(/Uint8Array|ArrayBuffer/u)
    }
    tx.destroy()
    key.destroy()
    pending.destroy()
    expect(() => key.takeBytes()).toThrow()
    await expect(initiate(tx, empty)).rejects.toThrow()
    await expect(pending.confirm(b)).rejects.toThrow()
  })
})

describe('SPAKE2 transcript encoding', () => {
  it('owns the inputs and preserves leading scalar zeros and uint64 little-endian lengths', () => {
    const point = new Uint8Array(32).fill(0xa5)
    const w = new Uint8Array(32)
    w[31] = 1
    const tx = new Transcript(
      { identity: new Uint8Array(256), publicPoint: point },
      { identity: empty, publicPoint: point }, point, w,
    )
    point.fill(0)
    w.fill(0)
    const tt = tx.takeBytes()
    expect(tt.slice(0, 8)).toEqual(Uint8Array.of(0, 1, 0, 0, 0, 0, 0, 0))
    expect(tt.slice(-72, -40)).toEqual(new Uint8Array(32).fill(0xa5))
    expect(tt.at(-1)).toBe(1)
  })

  it('rejects missing points and inconsistent scalar or point widths', () => {
    for (const n of [0, 31, 33]) {
      const invalid = '00'.repeat(n)
      expect(() => transcript({ ...first, w: invalid })).toThrow(TypeError)
      expect(() => transcript({ ...first, pA: invalid })).toThrow(TypeError)
    }
    expect(() => transcript({ ...first, pA: '', pB: '', sharedPoint: '' })).toThrow(TypeError)
  })
})
