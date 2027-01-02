import { linkAbortSignals } from '../../contracts/cancellation'
import type { PairingEndpoint } from '../../network/contracts/pairing-endpoint'
import { JoinSocket, PairingFailure, type PairingClock } from '../../transport/pairing/socket'
import type { WebSocketFactory } from '../../transport/websocket'

const CONNECT_MS = 8_000

// The worker and the delivery keys span socket changes. Only the current
// socket is disposable on transport failure. A deadline ends the whole phase.
export class PickupLifetime {
  readonly #controller: ReturnType<typeof linkAbortSignals>
  readonly #factory: WebSocketFactory
  readonly #clock: PairingClock
  #expires = Infinity
  #clear: (() => void) | undefined
  #socket: JoinSocket | undefined

  constructor(parent: AbortSignal, factory: WebSocketFactory, clock: PairingClock) {
    this.#controller = linkAbortSignals(parent)
    this.#factory = factory
    this.#clock = clock
    this.signal.addEventListener('abort', () => {
      this.#clear?.()
      this.disconnect()
    }, { once: true })
  }

  get signal() { return this.#controller.signal }

  now() { return this.#clock.now() }

  limit(milliseconds: number) {
    this.signal.throwIfAborted()
    this.#clear?.()
    this.#expires = this.#clock.now() + milliseconds
    this.#clear = this.#clock.schedule(milliseconds, this.#expire)
  }

  #expire = () => this.#controller.abort(new PairingFailure('timeout'))

  check() {
    // A resumed tab can process a queued worker reply ahead of overdue timers.
    if (this.#clock.now() >= this.#expires) this.#expire()
    this.signal.throwIfAborted()
  }

  async run<T>(work: () => Promise<T>): Promise<T> {
    this.check()
    let abort!: () => void
    const stopped = new Promise<never>((_, reject) => {
      abort = () => reject(this.signal.reason)
      this.signal.addEventListener('abort', abort, { once: true })
    })
    try {
      // WebCrypto can't be interrupted. Its protocol owner also observes the
      // signal and destroys results that settle after cancellation.
      return await Promise.race([stopped, work()])
    } finally {
      this.signal.removeEventListener('abort', abort)
    }
  }

  async pause(milliseconds: number) {
    let clear: (() => void) | undefined
    try {
      await this.run(() => new Promise<void>(resolve => {
        clear = this.#clock.schedule(milliseconds, resolve)
      }))
    } finally {
      clear?.()
    }
  }

  async connect(endpoint: PairingEndpoint) {
    this.check()
    const socket = new JoinSocket(endpoint, this.#factory, this.#clock)
    this.#socket = socket
    await socket.read('open', CONNECT_MS)
    this.check()
    return socket
  }

  disconnect() {
    this.#socket?.close()
    this.#socket = undefined
  }

  close() {
    this.#controller.abort()
  }
}
