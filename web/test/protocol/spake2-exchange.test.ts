import { inspect } from 'node:util'
import sodium from 'libsodium-wrappers-sumo'
import { beforeAll, describe, expect, it } from 'vitest'

import { PairingCode } from '../../src/pairing/code'
import { pairingContext, RECEIVER_IDENTITY, SENDER_IDENTITY } from '../../src/pairing/context'
import { respond } from '../../src/pairing/spake2/confirmation'
import { startExchange } from '../../src/pairing/spake2/exchange'
import { Transcript } from '../../src/pairing/spake2/transcript'
import { loadVectorFile } from '../vectors'

// Mirror Go's TestExchangeKnownAnswer until independent review of the profile.
const bytes = (hex: string) => Uint8Array.from(Buffer.from(hex, 'hex'))
const { cases } = loadVectorFile(new URL('../../../core/testvectors/pairing-derive.json', import.meta.url))
const vector = cases.find(v => v.name === 'leading-zero-scalar')!
const bigEndian = bytes(String(vector.wBigEndian))
const scalar = () => bigEndian.slice().reverse()
const x = () => bytes('0201' + '00'.repeat(30))
const pointA = bytes('ab8d558326303f006bcc52097d2e50e54c8b927ef4a72667e09338790bd1229d')
const pointB = bytes('f01b1920c65b001224457a110bf598fd24a9cfc9013afacbcb751605bb873e72')
const proofA = bytes('626b4a122e6c23aaceb9eeec1964cf4846503eaa66b1a284a79f994c6af35476')
const proofB = bytes('098f2c0d723eb01473acbffd7c85212565245caceed8b6a7c16e51ad9cdf81bd')
const expected = bytes('13a5f12891deb61ed77780fd12bbce59')
const identity = bytes('01' + '00'.repeat(31))
let aad: Uint8Array<ArrayBuffer>

beforeAll(async () => {
  const code = new PairingCode(String(vector.code))
  aad = (await pairingContext(String(vector.service), code.slot())).confirmationAAD
  await sodium.ready
})

describe('SPAKE2 receiver', () => {
  it('matches the Go exchange with owned buffers and one-shot handoffs', async () => {
    const w = scalar()
    const privateKey = x()
    const binding = aad.slice()
    const { pA, receiver } = await startExchange(w, binding, () => privateKey)
    expect(pA).toEqual(pointA)
    expect(inspect(receiver)).not.toMatch(/Uint8Array|ArrayBuffer/u)
    pA.fill(0)
    binding.fill(0)
    const peer = pointB.slice()
    const starting = receiver.initiate(peer)
    peer.fill(0)
    await expect(receiver.initiate(pointB)).rejects.toThrow()
    const { cA, pending } = await starting
    expect(w).toEqual(new Uint8Array(32))
    expect(privateKey).toEqual(new Uint8Array(32))
    expect(cA).toEqual(proofA)
    receiver.destroy()
    cA.fill(0)
    const key = await pending.confirm(proofB)
    expect(key.takeBytes()).toEqual(expected)
    expect(() => key.takeBytes()).toThrow()
    await expect(pending.confirm(proofB)).rejects.toThrow()
  })

  it('delays identity rejection until confirmation, even for a matching proof', async () => {
    const n = bytes('d3bfb518f44f3430f29d0c92af503865a1ed3281dc69b35dd868ba85f886c4ab')
    const pB = sodium.crypto_scalarmult_ed25519_noclamp(scalar(), n)
    const { pA, receiver } = await startExchange(scalar(), aad, x)
    const { cA, pending } = await receiver.initiate(pB)
    const encoder = new TextEncoder()
    const transcript = new Transcript(
      { identity: encoder.encode(RECEIVER_IDENTITY), publicPoint: pA },
      { identity: encoder.encode(SENDER_IDENTITY), publicPoint: pB },
      identity, bigEndian,
    )
    const { cB, key } = await respond(transcript, aad, cA)
    key.destroy()
    await expect(pending.confirm(cB)).rejects.toThrow(/confirmation failed/u)
    await expect(pending.confirm(cB)).rejects.toThrow(/consumed/u)
  })

  it('consumes the exchange on invalid input, disposal and cancellation', async () => {
    for (const mode of ['invalid', 'destroy', 'cancel']) {
      const w = scalar()
      const secret = x()
      const { receiver } = await startExchange(w, aad, () => secret)
      if (mode === 'destroy') receiver.destroy()
      const attempt = receiver.initiate(mode === 'invalid' ? identity : pointB)
      if (mode === 'cancel') receiver.destroy()
      await expect(attempt).rejects.toThrow()
      await expect(receiver.initiate(pointB)).rejects.toThrow()
      expect(w).toEqual(new Uint8Array(32))
      expect(secret).toEqual(new Uint8Array(32))
    }
  })

  it('rejects a changed context or a confirmation from another exchange', async () => {
    for (const binding of [new Uint8Array(32), aad]) {
      const { receiver } = await startExchange(scalar(), binding, binding === aad ? undefined : x)
      const { pending } = await receiver.initiate(pointB)
      await expect(pending.confirm(proofB)).rejects.toThrow(/confirmation failed/u)
      await expect(pending.confirm(proofB)).rejects.toThrow(/consumed/u)
    }
  })

  it('clears the password scalar on randomness failure', async () => {
    const w = scalar()
    await expect(startExchange(w, aad, () => { throw new Error('rng') })).rejects.toThrow('rng')
    expect(w).toEqual(new Uint8Array(32))
  })
})
