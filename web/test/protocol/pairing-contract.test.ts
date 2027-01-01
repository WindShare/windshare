import { inspect } from 'node:util'
import { describe, expect, it } from 'vitest'

import { canonicalPairingEndpoint, type PairingEndpoint } from '../../src/network/contracts/pairing-endpoint'
import { PairingCode } from '../../src/pairing/code'
import { loadVectorFile, type VectorCase } from '../vectors'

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

const vectors = loadVectorFile(new URL('../../../core/testvectors/pairing.json', import.meta.url))
const codes = vectors.cases.find(group => group.name === 'codes') as Cases<CodeVector>
const endpoints = vectors.cases.find(group => group.name === 'endpoints') as Cases<PairingEndpoint>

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
