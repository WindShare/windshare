const POINT_BYTES = 32

export class PeerPoint {
  readonly #encoded: Uint8Array<ArrayBuffer>

  private constructor(encoded: Uint8Array<ArrayBuffer>) {
    this.#encoded = encoded
  }

  static async decode(encoded: Uint8Array): Promise<PeerPoint> {
    if (encoded.byteLength !== POINT_BYTES) throw new TypeError('Invalid SPAKE2 peer point')

    // The frame buffer can be reused while the pairing backend initializes.
    const owned = new Uint8Array(encoded)
    const { default: sodium } = await import('libsodium-wrappers-sumo')
    await sodium.ready
    // The wire profile excludes mixed-order points as well as small orders.
    if (!sodium.crypto_core_ed25519_is_valid_point(owned)) {
      throw new TypeError('Invalid SPAKE2 peer point')
    }
    return new PeerPoint(owned)
  }

  bytes(): Uint8Array<ArrayBuffer> {
    return this.#encoded.slice()
  }
}
