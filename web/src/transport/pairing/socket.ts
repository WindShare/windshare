import type { PairingEndpoint } from '../../network/contracts/pairing-endpoint'
import { encodeJoinCommand, parseJoinEvent, type JoinCommand, type JoinEvent } from '../../pairing/wire'
import { WEBSOCKET_CLOSING, WEBSOCKET_OPEN, type WebSocketFactory, type WebSocketPort } from '../websocket'

export interface PairingClock {
  now(): number
  schedule(milliseconds: number, fire: () => void): () => void
}

export const browserClock: PairingClock = {
  now: () => Date.now(),
  schedule(milliseconds, fire) {
    const timer = globalThis.setTimeout(fire, milliseconds)
    return () => globalThis.clearTimeout(timer)
  },
}

type Refusal = Extract<JoinEvent, { kind: 'refused' }>['reason']
type Event = Exclude<JoinEvent, { kind: 'refused' }> | { kind: 'open' }

export class PairingFailure extends Error {
  readonly reason: 'network' | 'timeout' | 'protocol' | Refusal

  constructor(reason: PairingFailure['reason']) {
    super(reason)
    this.reason = reason
  }
}

interface Waiter {
  receive(event: Event): void
  reject(error: PairingFailure): void
}

// A socket carries one lockstep conversation. Never queue speculative frames
// across a proof write, even when the worker takes several turns to reply.
export class JoinSocket {
  readonly #socket: WebSocketPort
  readonly #clock: PairingClock
  #failure?: PairingFailure
  #waiting: Waiter | undefined
  #delivered = false
  #duplicate: Extract<Event, { kind: 'delivered' }> | undefined

  constructor(endpoint: PairingEndpoint, factory: WebSocketFactory, clock: PairingClock) {
    this.#clock = clock
    try {
      this.#socket = factory(endpoint.joinURL)
    } catch {
      throw new PairingFailure('network')
    }
    this.#socket.binaryType = 'arraybuffer'
    this.#socket.addEventListener('open', this.#open)
    this.#socket.addEventListener('message', this.#message)
    this.#socket.addEventListener('error', this.#disconnect)
    this.#socket.addEventListener('close', this.#disconnect)
  }

  #open = () => this.#receive({ kind: 'open' })
  #disconnect = () => this.close()

  #message = ({ data }: MessageEvent<unknown>) => {
    if (!(data instanceof ArrayBuffer)) return this.close('protocol')
    try {
      const event = parseJoinEvent(new Uint8Array(data))
      if (event.kind === 'refused') this.close(event.reason)
      else this.#receive(event)
    } catch {
      this.close('protocol')
    }
  }

  #receive(event: Event) {
    const waiting = this.#waiting
    if (waiting) {
      this.#waiting = undefined
      if (event.kind === 'delivered') this.#delivered = true
      waiting.receive(event)
    } else if (this.#delivered && event.kind === 'delivered' && !this.#duplicate) {
      // One duplicate can race decryption/signing. Only the opened delivery
      // can authorize replay of its own receipt.
      this.#duplicate = event
    } else {
      this.close('protocol')
    }
  }

  async read<K extends Event['kind']>(kind: K, timeoutMs: number): Promise<Extract<Event, { kind: K }>> {
    if (this.#failure) throw this.#failure
    if (this.#waiting) throw new PairingFailure('protocol')
    if (kind === 'open' && this.#socket.readyState === WEBSOCKET_OPEN) {
      return { kind: 'open' } as Extract<Event, { kind: K }>
    }
    const queued = this.#duplicate
    this.#duplicate = undefined
    const cancel = this.#clock.schedule(timeoutMs, () => this.close('timeout'))
    try {
      const event = queued ?? await new Promise<Event>((receive, reject) => {
        this.#waiting = { receive, reject }
      })
      if (event.kind !== kind) throw new PairingFailure('protocol')
      return event as Extract<Event, { kind: K }>
    } finally {
      cancel()
    }
  }

  send(command: JoinCommand): void {
    if (this.#failure) throw this.#failure
    // WebSocket.send silently drops writes in CLOSING and CLOSED.
    if (this.#socket.readyState !== WEBSOCKET_OPEN) throw new PairingFailure('network')
    const frame = encodeJoinCommand(command)
    try {
      this.#socket.send(frame)
    } catch {
      throw new PairingFailure('network')
    } finally {
      frame.fill(0)
    }
  }

  close(reason: PairingFailure['reason'] = 'network'): void {
    if (this.#failure) return
    this.#failure = new PairingFailure(reason)
    this.#socket.removeEventListener('open', this.#open)
    this.#socket.removeEventListener('message', this.#message)
    this.#socket.removeEventListener('error', this.#disconnect)
    this.#socket.removeEventListener('close', this.#disconnect)
    this.#waiting?.reject(this.#failure)
    this.#waiting = undefined
    this.#duplicate = undefined
    if (this.#socket.readyState < WEBSOCKET_CLOSING) this.#socket.close()
  }
}
