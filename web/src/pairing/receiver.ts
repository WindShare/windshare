import { defaultCryptoRuntime } from '../crypto/webcrypto'
import type { PairingCode } from './code'
import type { PairingContext } from './context'
import { deliveryReceiver, type DeliveryReceiver } from './delivery'
import type { Pending } from './spake2/confirmation'
import { SharedKey } from './spake2/shared-key'
import { HASH_BYTES, KEY_BYTES, POINT_BYTES } from './spake2/suite'

type Bytes = Uint8Array<ArrayBuffer>
export type ReceiverRequest =
  | { kind: 'password', bytes: Bytes, salt: Bytes, aad: Bytes }
  | { kind: 'pB', bytes: Bytes }
  | { kind: 'cB', bytes: Bytes }
export interface ReceiverReply {
  readonly kind: 'pA' | 'cA' | 'key'
  readonly bytes: Bytes
}

const replies = {
  password: { kind: 'pA', size: POINT_BYTES, next: 'pB' },
  pB: { kind: 'cA', size: HASH_BYTES, next: 'cB' },
  cB: { kind: 'key', size: KEY_BYTES, next: 'closed' },
} as const

type Step = ReceiverRequest['kind']

interface PickupReceiver {
  initiate(pB: Uint8Array): Promise<{ cA: Bytes, delivery: DeliveryReceiver }>
  destroy(): void
}

class Attempt {
  readonly #runtime = defaultCryptoRuntime()
  readonly #worker: Worker
  readonly #signal: AbortSignal
  #step: Step | 'closed' = 'password'
  #waiting: { resolve(bytes: Bytes): void, reject(reason: unknown): void } | undefined

  constructor(signal: AbortSignal) {
    // Termination also interrupts synchronous scrypt and discards the WASM heap.
    this.#worker = new Worker(new URL('./receiver-worker.ts', import.meta.url), { type: 'module' })
    this.#signal = signal
    signal.addEventListener('abort', this.#abort)
    this.#worker.onerror = this.#fail
    this.#worker.onmessageerror = this.#fail
    this.#worker.onmessage = ({ data }: MessageEvent<ReceiverReply | null>) => this.#receive(data)
  }

  #abort = () => this.#close(this.#signal.reason)
  #fail = () => this.#close(new Error('Pairing exchange failed'))

  #close(reason?: unknown) {
    if (this.#step === 'closed') return
    this.#step = 'closed'
    this.#signal.removeEventListener('abort', this.#abort)
    this.#worker.terminate()
    this.#waiting?.reject(reason)
    this.#waiting = undefined
  }

  #receive(reply: ReceiverReply | null) {
    const expected = this.#step === 'closed' ? undefined : replies[this.#step]
    if (!expected || !this.#waiting || reply?.kind !== expected.kind ||
        !(reply.bytes instanceof Uint8Array) || reply.bytes.byteLength !== expected.size) {
      if (reply?.bytes instanceof Uint8Array) reply.bytes.fill(0)
      this.#fail()
      return
    }
    const { resolve } = this.#waiting
    this.#waiting = undefined
    if (expected.next === 'closed') this.#close()
    else this.#step = expected.next
    resolve(reply.bytes)
  }

  async #request(request: ReceiverRequest): Promise<Bytes> {
    this.#signal.throwIfAborted()
    if (this.#step !== request.kind || this.#waiting) throw new Error('Pairing step already consumed')
    const bytes = await new Promise<Bytes>((resolve, reject) => {
      this.#waiting = { resolve, reject }
      try {
        this.#worker.postMessage(request, [request.bytes.buffer])
      } catch {
        this.#fail()
      }
    })
    // A queued resolution can outlive the pickup intent that requested it.
    if (this.#signal.aborted) {
      bytes.fill(0)
      throw this.#signal.reason
    }
    return bytes
  }

  async start(password: Bytes, context: PairingContext) {
    const pA = await this.#request({
      kind: 'password', bytes: password, salt: context.wSalt, aad: context.confirmationAAD,
    })
    const receiver: PickupReceiver = {
      initiate: pB => this.#initiate(pB),
      destroy: () => this.#destroy('pB'),
    }
    return { pA, receiver }
  }

  async #initiate(pB: Uint8Array) {
    const cA = await this.#frame('pB', pB)
    const pending: Pending = {
      confirm: async cB => {
        const key = await this.#frame('cB', cB)
        return new SharedKey(key)
      },
      destroy: () => this.#destroy('cB'),
    }
    // The pickup intent outlives the worker. Keep Ke inside the protocol and
    // preserve the same cancellation authority through capability handoff.
    return { cA, delivery: deliveryReceiver(pending, this.#signal, this.#runtime) }
  }

  #frame(step: 'pB' | 'cB', input: Uint8Array) {
    if (input.byteLength !== (step === 'pB' ? POINT_BYTES : HASH_BYTES)) {
      if (this.#step === step && !this.#waiting) this.#fail()
      throw new Error('Invalid pairing frame')
    }
    // Transfer only this frame, even if the transport reuses a larger backing buffer.
    return this.#request({ kind: step, bytes: new Uint8Array(input) })
  }

  #destroy(step: Step) {
    // Once handed off, disposing the previous handle cannot cancel its successor.
    if (this.#step === step) this.#close(new Error('Pairing exchange cancelled'))
  }
}

export async function startReceiver(context: PairingContext, code: PairingCode, signal: AbortSignal) {
  signal.throwIfAborted()
  if (context.slot !== code.slot()) throw new TypeError('Pairing slot mismatch')
  const password = new TextEncoder().encode(code.secretDigits())
  try {
    return await new Attempt(signal).start(password, context)
  } finally {
    if (password.byteLength) password.fill(0)
  }
}
