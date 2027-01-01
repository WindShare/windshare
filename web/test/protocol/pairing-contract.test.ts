import { inspect } from 'node:util'
import { describe, expect, it } from 'vitest'

import { canonicalPairingEndpoint, type PairingEndpoint } from '../../src/network/contracts/pairing-endpoint'
import { assertPairingSlot, PairingCode, type PairingSlot } from '../../src/pairing/code'
import { pairingContext, RECEIVER_IDENTITY, SENDER_IDENTITY } from '../../src/pairing/context'
import { b64ToBytes, loadVectorFile, type VectorCase } from '../vectors'

interface Cases<T> extends VectorCase {
  readonly accepted: readonly (T & { readonly raw: string })[]
  readonly rejected: readonly string[]
}

interface CodeVector {
  readonly slot: string
  readonly secret: string
  readonly digits: string
  readonly display: string
}

interface ContextVectors extends VectorCase {
  readonly identityA: string
  readonly identityB: string
  readonly bindings: readonly {
    readonly service: string
    readonly slot: string
    readonly baseURL: string
    readonly wSalt: string
    readonly confirmationAAD: string
  }[]
}

const vectors = loadVectorFile(new URL('../../../core/testvectors/pairing.json', import.meta.url))
const codes = vectors.cases.find(group => group.name === 'codes') as Cases<CodeVector>
const endpoints = vectors.cases.find(group => group.name === 'endpoints') as Cases<PairingEndpoint>
const contexts = vectors.cases.find(group => group.name === 'contexts') as ContextVectors

describe('pickup codes', () => {
  it.each(codes.accepted)('preserves every digit of $raw', vector => {
    const code = new PairingCode(vector.raw)
    expect(code.slot()).toBe(vector.slot)
    expect(code.secretDigits()).toBe(vector.secret)
    expect(code.digits()).toBe(vector.digits)
    expect(code.display()).toBe(vector.display)
  })

  it.each(codes.rejected)('rejects %j', raw => {
    expect(() => new PairingCode(raw)).toThrow(TypeError)
  })

  it('keeps credentials out of diagnostics and serialization', () => {
    const code = new PairingCode('042 193 605')
    for (const output of [String(code), inspect(code), JSON.stringify(code), JSON.stringify({ ...code })]) {
      expect(output).not.toContain(code.secretDigits())
      expect(output).not.toContain(code.display())
    }
    const malformed = () => new PairingCode(code.digits() + 'x')
    expect(malformed).toThrow(TypeError)
    expect(malformed).not.toThrow(/193605/u)
  })
})

describe('pairing service addresses', () => {
  it('rejects malformed UTF-16 before URL can substitute another mount', () => {
    expect(() => canonicalPairingEndpoint('https://example.org/\ud800')).toThrow(TypeError)
  })

  it.each(endpoints.accepted)('binds both roles to one identity for $raw', ({ raw, ...expected }) => {
    expect(canonicalPairingEndpoint(raw)).toEqual(expected)
    expect(canonicalPairingEndpoint(expected.baseURL)).toEqual(expected)
  })

  it.each(endpoints.rejected)('rejects %j', raw => {
    expect(() => canonicalPairingEndpoint(raw)).toThrow(TypeError)
  })
})

describe('pairing context', () => {
  it('assigns A to the receiver and B to the sender', () => {
    expect(RECEIVER_IDENTITY).toBe(contexts.identityA)
    expect(SENDER_IDENTITY).toBe(contexts.identityB)
  })

  it.each(contexts.bindings)('binds $service and slot $slot', async vector => {
    const { slot } = vector
    assertPairingSlot(slot)
    const ctx = await pairingContext(vector.service, slot)
    expect(ctx.endpoint).toEqual(canonicalPairingEndpoint(vector.baseURL))
    expect(ctx.slot).toBe(slot)
    expect(ctx.wSalt).toEqual(b64ToBytes(vector.wSalt))
    expect(ctx.confirmationAAD).toEqual(b64ToBytes(vector.confirmationAAD))
  })

  it('keeps retries independent of the secret and earlier buffers', async () => {
    const service = 'https://example.org/' + 'x'.repeat(2 ** 14)
    const ctx = await pairingContext(service, new PairingCode('042 193 605').slot())
    const other = await pairingContext(service, new PairingCode('042 000 000').slot())
    ctx.wSalt.fill(0)
    ctx.confirmationAAD.fill(0)
    expect(ctx.wSalt).toEqual(other.wSalt)
    expect(ctx.confirmationAAD).toEqual(other.confirmationAAD)
  })

  it('rejects invalid service and slot inputs at the protocol boundary', async () => {
    const service = 'https://example.org'
    const slot = new PairingCode('000000000').slot()
    await expect(pairingContext(service + '?route=west', slot)).rejects.toThrow(TypeError)
    for (const raw of ['', '42', '０４２', '0-2', '042193605']) {
      await expect(pairingContext(service, raw as PairingSlot)).rejects.toThrow(TypeError)
    }
  })
})
