import type { PairingCode } from './code'
import type { PairingContext } from './context'

const SCALAR_BYTES = 32

class PasswordScalar {
  #littleEndian: Uint8Array | undefined

  constructor(bytes: Uint8Array) {
    this.#littleEndian = bytes
  }

  // RFC 9382 §3.3 reverses the scalar only at the transcript boundary.
  // Clearing one transcript's input must leave the native scalar intact.
  transcriptBytes(): Uint8Array<ArrayBuffer> {
    if (!this.#littleEndian) throw new Error('Pairing scalar destroyed')
    return this.#littleEndian.slice().reverse()
  }

  destroy(): void {
    this.#littleEndian?.fill(0)
    this.#littleEndian = undefined
  }
}

export type { PasswordScalar }

export async function deriveW(
  context: PairingContext, code: PairingCode, signal: AbortSignal,
): Promise<PasswordScalar> {
  signal.throwIfAborted()
  if (context.slot !== code.slot()) throw new TypeError('Pairing slot mismatch')

  // Each submission owns its WASM heap. Termination interrupts synchronous
  // scrypt even when a new pickup supersedes one that is already running.
  const worker = new Worker(new URL('./derive-worker.ts', import.meta.url), { type: 'module' })
  const lifetime = new AbortController()
  const password = new TextEncoder().encode(code.secretDigits())
  try {
    return await new Promise<PasswordScalar>((resolve, reject) => {
      const fail = () => reject(new Error('Pairing derivation failed'))
      worker.onerror = fail
      worker.onmessageerror = fail
      worker.onmessage = ({ data }: MessageEvent<unknown>) => {
        if (data instanceof Uint8Array && data.byteLength === SCALAR_BYTES) {
          resolve(new PasswordScalar(data))
        } else {
          fail()
        }
      }
      signal.addEventListener('abort', () => reject(signal.reason), { signal: lifetime.signal })
      worker.postMessage({ password, salt: context.wSalt }, [password.buffer])
    })
  } finally {
    lifetime.abort()
    if (password.byteLength) password.fill(0)
    worker.terminate()
  }
}
