import { describe, expect, it } from 'vitest'

import { PairingCode } from '../../src/pairing/code'
import { pairingContext } from '../../src/pairing/context'
import { deriveScalar } from '../../src/pairing/password'
import { startReceiver } from '../../src/pairing/receiver'
import { loadVectorFile, type VectorCase } from '../vectors'

interface DerivationVector extends VectorCase {
  service: string
  code: string
  wBigEndian: string
}

const file = loadVectorFile(new URL('../../../core/testvectors/pairing-derive.json', import.meta.url))
const vectors = file.cases as DerivationVector[]

describe('pairing password scalar', () => {
  it.each(vectors)('reduces the native little-endian scalar for $name', async v => {
    const code = new PairingCode(v.code)
    const ctx = await pairingContext(v.service, code.slot())
    const password = new TextEncoder().encode(code.secretDigits())
    const scalar = await deriveScalar(password, ctx.wSalt)
    expect(scalar).toEqual(Uint8Array.from(Buffer.from(v.wBigEndian, 'hex')).reverse())
  })

  it('rejects a different slot or a cancelled submission before starting a worker', async () => {
    const code = new PairingCode('042 000 000')
    const other = new PairingCode('043 000 000')
    const ctx = await pairingContext('https://example.org', code.slot())
    const controller = new AbortController()
    await expect(startReceiver(ctx, other, controller.signal)).rejects.toThrow(TypeError)
    controller.abort()
    await expect(startReceiver(ctx, code, controller.signal)).rejects.toBe(controller.signal.reason)
  })
})
