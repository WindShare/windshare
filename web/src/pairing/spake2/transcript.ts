const LENGTH_BYTES = 8
// Both edwards25519 and the RFC's P-256 fixtures encode w in 32 bytes.
const SCALAR_BYTES = 32

export interface Party {
  readonly identity: Uint8Array
  readonly publicPoint: Uint8Array
}

// The group implementation must validate the points before this step.
// Only w uses big-endian integer encoding, regardless of point encoding.
export class Transcript {
  #encoded: Uint8Array<ArrayBuffer> | undefined

  constructor(a: Party, b: Party, sharedPoint: Uint8Array, wBigEndian: Uint8Array) {
    const pointBytes = sharedPoint.byteLength
    if (pointBytes === 0 || a.publicPoint.byteLength !== pointBytes ||
        b.publicPoint.byteLength !== pointBytes || wBigEndian.byteLength !== SCALAR_BYTES) {
      throw new TypeError('Invalid SPAKE2 transcript')
    }

    const fields = [a.identity, b.identity, a.publicPoint, b.publicPoint, sharedPoint, wBigEndian]
    const size = fields.reduce((sum, field) => sum + LENGTH_BYTES + field.byteLength, 0)
    const encoded = new Uint8Array(size)
    const view = new DataView(encoded.buffer)
    let offset = 0
    for (const field of fields) {
      view.setBigUint64(offset, BigInt(field.byteLength), true)
      offset += LENGTH_BYTES
      encoded.set(field, offset)
      offset += field.byteLength
    }
    this.#encoded = encoded
  }

  takeBytes(): Uint8Array<ArrayBuffer> {
    const encoded = this.#encoded
    this.#encoded = undefined
    if (!encoded) throw new Error('SPAKE2 transcript already consumed')
    return encoded
  }

  destroy(): void {
    this.#encoded?.fill(0)
    this.#encoded = undefined
  }
}
