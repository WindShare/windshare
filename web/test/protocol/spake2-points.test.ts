import { describe, expect, it } from 'vitest'
import { PeerPoint } from '../../src/pairing/spake2/point'
import { loadVectorFile, type VectorCase } from '../vectors'

interface PointVector extends VectorCase {
  pointHex: string
  accepted: boolean
}

const file = loadVectorFile(new URL('../../../core/testvectors/spake2-points.json', import.meta.url))

describe('SPAKE2 edwards25519 peer points', () => {
  it.each(file.cases as PointVector[])('$name', async ({ pointHex, accepted }) => {
    const frame = Buffer.from(pointHex, 'hex')
    const pending = PeerPoint.decode(frame)
    frame.fill(0)
    if (!accepted) {
      await expect(pending).rejects.toThrow(TypeError)
      return
    }
    const point = await pending
    point.bytes().fill(0)
    expect(Buffer.from(point.bytes()).toString('hex')).toBe(pointHex)
  })
})
