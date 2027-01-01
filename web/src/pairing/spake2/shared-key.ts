import { KEY_BYTES } from './suite'

// Only confirmed Ke can cross the worker boundary. Its next owner consumes
// the buffer once, without retaining another copy in the exchange.
export class SharedKey {
  #ke: Uint8Array<ArrayBuffer> | undefined

  constructor(ke: Uint8Array<ArrayBuffer>) {
    if (ke.byteLength !== KEY_BYTES) throw new TypeError('Invalid SPAKE2 key')
    this.#ke = ke
  }

  takeBytes(): Uint8Array<ArrayBuffer> {
    const ke = this.#ke
    this.#ke = undefined
    if (!ke) throw new Error('SPAKE2 shared key already consumed')
    return ke
  }

  destroy(): void {
    this.#ke?.fill(0)
    this.#ke = undefined
  }
}
