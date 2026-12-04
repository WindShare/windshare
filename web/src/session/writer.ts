import type { FrameChannel } from '../contracts/channel'
import { MESSAGE_KIND, type MessageKind, type SessionMessage } from './message'
import { SessionRuntimeError } from './runtime-types'

// Outbound receiver control admission splits into a shared regular pool
// (normal + background, with background sub-capped inside it) and a dedicated
// urgent pool outside it (total max 256 + 32 = 288 queued frames).
export const SESSION_REGULAR_CONTROL_QUEUE = 256
export const SESSION_URGENT_CONTROL_QUEUE = 32
export const SESSION_BACKGROUND_CONTROL_QUEUE = 64
export const SESSION_SEND_TIMEOUT_MILLISECONDS = 30_000
const CONTROL_NORMAL_BURST_LIMIT = 8

type ControlTier = 'urgent' | 'normal' | 'background'
type OutboundPhase = 'queued' | 'sealing' | 'sending' | 'sent' | 'withdrawn' | 'failed'
export type SendTransition =
  | 'send_queued' | 'send_sealing' | 'send_sending' | 'send_completed'
  | 'send_withdrawn' | 'send_abandoned' | 'send_failed'

interface EnvelopeSealer {
  seal(plaintext: Uint8Array): Promise<Uint8Array<ArrayBuffer>>
}

export interface OutboundSend {
  readonly completion: Promise<void>
  /** Only an unsealed withdrawal proves the peer cannot observe this message. */
  cancel(reason: unknown): 'withdrawn' | 'committed'
}

interface OutboundItem {
  readonly message: SessionMessage
  readonly queue: OutboundItem[]
  readonly resolve: () => void
  readonly reject: (reason: unknown) => void
  phase: OutboundPhase
  abandoned: boolean
}

// Mirrors core/session/protocolsession DirectionReceiverToSender: data fragments
// and session_terminal frames are strictly Sender -> Receiver.
const RECEIVER_OUTBOUND_KINDS: ReadonlySet<MessageKind> = new Set([
  MESSAGE_KIND.listChildren,
  MESSAGE_KIND.openRevisions,
  MESSAGE_KIND.renewLease,
  MESSAGE_KIND.releaseLease,
  MESSAGE_KIND.requestBlocks,
  MESSAGE_KIND.cancel,
  MESSAGE_KIND.operationError,
  MESSAGE_KIND.laneAttach,
  MESSAGE_KIND.peerOffer,
  MESSAGE_KIND.peerCandidate,
  MESSAGE_KIND.peerPathControl,
  MESSAGE_KIND.turnControl,
])

// Urgent headroom is reserved for small lane-admission and path/TURN controls
// so an already-open P2P lane can attach immediately; peer_offer stays in
// normal behind lane_attach (larger SDP for a speculative attempt) while
// remaining ahead of trickle peer_candidate bursts via #hasPendingPeerHandshake.
function classifyControlTier(kind: MessageKind): ControlTier {
  if (
    kind === MESSAGE_KIND.laneAttach ||
    kind === MESSAGE_KIND.peerPathControl ||
    kind === MESSAGE_KIND.turnControl
  ) {
    return 'urgent'
  }
  if (kind === MESSAGE_KIND.peerCandidate) {
    return 'background'
  }
  return 'normal'
}

/**
 * Owns ordered receiver control delivery independently of caller lifetime.
 * The browser session only plays the receiver role, so sender-only frames
 * (block fragments and session_terminal) are unrepresentable here.
 */
export class SessionWriter {
  readonly #channel: FrameChannel
  readonly #sealer: EnvelopeSealer
  readonly #onFailure: (reason: unknown) => void
  readonly #observe: ((message: SessionMessage, transition: SendTransition, failure?: unknown) => void) | undefined
  readonly #controlUrgent: OutboundItem[] = []
  readonly #controlNormal: OutboundItem[] = []
  readonly #controlBackground: OutboundItem[] = []
  readonly #lifetime = new AbortController()
  #active: OutboundItem | undefined
  #deliveryTimer: ReturnType<typeof setTimeout> | undefined
  #normalControlBurst = 0
  #running = false

  constructor(channel: FrameChannel, sealer: EnvelopeSealer, options: {
    readonly onFailure: (reason: unknown) => void
    readonly observe?: (message: SessionMessage, transition: SendTransition, failure?: unknown) => void
  }) {
    this.#channel = channel
    this.#sealer = sealer
    this.#onFailure = options.onFailure
    this.#observe = options.observe
  }

  enqueue(message: SessionMessage): OutboundSend {
    this.#lifetime.signal.throwIfAborted()
    if (message.data || !RECEIVER_OUTBOUND_KINDS.has(message.kind)) {
      throw new SessionRuntimeError('session', 'Receiver session writer only sends receiver control messages')
    }
    if (!this.#hasQueueCapacity(message.kind)) {
      throw new SessionRuntimeError('lane', 'Session writer queue is full')
    }
    const queue = this.#targetQueue(message.kind)
    let item!: OutboundItem
    const completion = new Promise<void>((resolve, reject) => {
      item = { message, queue, resolve, reject, phase: 'queued', abandoned: false }
      queue.push(item)
    })
    this.#trace(item, 'send_queued')
    this.#run()
    return {
      completion,
      cancel: reason => this.#cancel(item, reason),
    }
  }

  async send(message: SessionMessage, options: {
    readonly signal?: AbortSignal
  } = {}): Promise<void> {
    options.signal?.throwIfAborted()
    const delivery = this.enqueue(message)
    const abort = () => delivery.cancel(options.signal?.reason)
    options.signal?.addEventListener('abort', abort, { once: true })
    if (options.signal?.aborted) abort()
    try {
      await delivery.completion
    } finally {
      options.signal?.removeEventListener('abort', abort)
    }
  }

  cancelPendingMessages(operationId: bigint, reason: unknown): void {
    const items = [
      ...this.#controlUrgent,
      ...this.#controlNormal,
      ...this.#controlBackground,
    ]
    if (this.#active !== undefined) items.unshift(this.#active)
    for (const item of items) {
      if (item.message.kind !== MESSAGE_KIND.cancel &&
          item.message.operationId === operationId) {
        this.#cancel(item, reason)
      }
    }
  }

  fail(reason: unknown): void {
    if (this.#lifetime.signal.aborted) return
    this.#lifetime.abort(reason)
    clearTimeout(this.#deliveryTimer)
    this.#normalControlBurst = 0
    const items = [
      ...this.#controlUrgent.splice(0),
      ...this.#controlNormal.splice(0),
      ...this.#controlBackground.splice(0),
    ]
    if (this.#active !== undefined) items.unshift(this.#active)
    for (const item of items) {
      item.phase = 'failed'
      item.reject(this.#lifetime.signal.reason)
      this.#trace(item, 'send_failed')
    }
  }

  #targetQueue(kind: MessageKind): OutboundItem[] {
    const tier = classifyControlTier(kind)
    if (tier === 'urgent') return this.#controlUrgent
    if (tier === 'background') return this.#controlBackground
    return this.#controlNormal
  }

  #hasQueueCapacity(kind: MessageKind): boolean {
    // Urgent controls keep dedicated headroom independent of normal/background
    // saturation; background candidates stay sub-capped within the regular pool.
    const tier = classifyControlTier(kind)
    if (tier === 'urgent') return this.#controlUrgent.length < SESSION_URGENT_CONTROL_QUEUE
    const regularCount = this.#controlNormal.length + this.#controlBackground.length
    if (tier === 'background') {
      return this.#controlBackground.length < SESSION_BACKGROUND_CONTROL_QUEUE &&
        regularCount < SESSION_REGULAR_CONTROL_QUEUE
    }
    return regularCount < SESSION_REGULAR_CONTROL_QUEUE
  }

  #controlQueuedCount(): number {
    return (
      this.#controlUrgent.length +
      this.#controlNormal.length +
      this.#controlBackground.length
    )
  }

  #hasPendingPeerHandshake(): boolean {
    return this.#controlNormal.some(item => item.message.kind === MESSAGE_KIND.peerOffer)
  }

  #popNext(): OutboundItem | undefined {
    const urgent = this.#controlUrgent.shift()
    if (urgent !== undefined) return urgent
    // Bound consecutive normal control frames when trickle ICE candidates wait
    // so heavy request bursts cannot starve P2P recovery, while never letting
    // a candidate overtake a queued peer_offer.
    if (
      this.#normalControlBurst >= CONTROL_NORMAL_BURST_LIMIT &&
      this.#controlBackground.length > 0 &&
      !this.#hasPendingPeerHandshake()
    ) {
      this.#normalControlBurst = 0
      return this.#controlBackground.shift()
    }
    const normal = this.#controlNormal.shift()
    if (normal !== undefined) {
      // Only accumulate fairness debt while background candidates are actually
      // waiting so idle history never penalizes future normal controls.
      this.#normalControlBurst = this.#controlBackground.length > 0 ? this.#normalControlBurst + 1 : 0
      return normal
    }
    this.#normalControlBurst = 0
    return this.#controlBackground.shift()
  }

  #cancel(item: OutboundItem, reason: unknown): 'withdrawn' | 'committed' {
    if (item.phase === 'withdrawn') return 'withdrawn'
    if (item.phase === 'queued') {
      const index = item.queue.indexOf(item)
      if (index >= 0) item.queue.splice(index, 1)
      if (item.queue === this.#controlBackground && this.#controlBackground.length === 0) {
        this.#normalControlBurst = 0
      }
      item.phase = 'withdrawn'
      item.reject(reason)
      this.#trace(item, 'send_withdrawn')
      return 'withdrawn'
    }
    // Sealing may already consume the next sequence. Rejecting the caller must
    // neither skip this frame nor release the serialized writer turn.
    if (!item.abandoned && item.phase !== 'sent' && item.phase !== 'failed') {
      item.abandoned = true
      item.reject(reason)
      this.#trace(item, 'send_abandoned')
    }
    return 'committed'
  }

  #run(): void {
    if (this.#running) return
    this.#running = true
    this.#drain().finally(() => {
      this.#running = false
      if (this.#controlQueuedCount() > 0) this.#run()
    }).catch(() => undefined)
  }

  async #drain(): Promise<void> {
    while (!this.#lifetime.signal.aborted) {
      const item = this.#popNext()
      if (item === undefined) return
      this.#active = item
      item.phase = 'sealing'
      this.#trace(item, 'send_sealing')
      // The deadline belongs to delivery, not to its possibly abandoned caller.
      // Expiry retires the lane; it never permits a later sequence on this lane.
      this.#deliveryTimer = setTimeout(() => this.#retire(new SessionRuntimeError(
        'lane', 'Session lane send timed out',
      )), SESSION_SEND_TIMEOUT_MILLISECONDS)
      try {
        const frame = await this.#sealer.seal(item.message.plaintext)
        this.#lifetime.signal.throwIfAborted()
        item.phase = 'sending'
        this.#trace(item, 'send_sending')
        await this.#sendFrame(frame)
        this.#lifetime.signal.throwIfAborted()
        item.phase = 'sent'
        item.resolve()
        this.#trace(item, 'send_completed')
      } catch (error) {
        this.#retire(error)
        return
      } finally {
        clearTimeout(this.#deliveryTimer)
        this.#deliveryTimer = undefined
        this.#active = undefined
      }
    }
  }

  async #sendFrame(frame: Uint8Array): Promise<void> {
    try {
      await this.#channel.send(frame, this.#lifetime.signal)
    } catch (cause) {
      this.#lifetime.signal.throwIfAborted()
      // Physical delivery can fail before lane detachment reaches queued callers.
      // Scope it here so those callers can retry another authenticated lane.
      throw new SessionRuntimeError('lane', 'Session lane delivery failed', { cause })
    }
  }

  #retire(reason: unknown): void {
    if (this.#lifetime.signal.aborted) return
    this.fail(reason)
    this.#onFailure(reason)
  }

  #trace(item: OutboundItem, transition: SendTransition): void {
    try {
      this.#observe?.(item.message, transition, transition === 'send_failed' ? this.#lifetime.signal.reason : undefined)
    } catch {
      // Observers cannot change ownership of a sequence or queued frame.
    }
  }
}
