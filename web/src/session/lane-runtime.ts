import { observeProtocolFailure } from './failure-diagnostics'
import type { ShareDescriptor } from '../catalog/records'
import { capacityWaitFailure } from '../contracts/capacity'
import type { ChannelLivenessProbeOptions, FrameChannel } from '../contracts/channel'
import { ProtocolViolationError } from '../protocol/error'
import { EnvelopeError, EnvelopeOpener, EnvelopeSealer } from './envelope'
import { protocolMessageKindV1, type ProtocolTraceSource } from './diagnostics'
import { createProtocolOperationIdentity, createProtocolSessionIdentity } from './identities'
import { SessionWriter } from './writer'
export * from './writer'
import {
  decodeMessage,
  MessageError,
  validateSenderControlBody,
} from './message'
import type { OperationRouter } from './operation-router'
import { SessionRuntimeError, type LaneCloseReason, type LaneTermination } from './runtime-types'
import type { SessionKeys } from './transcript'

export class SessionLane {
  classifyCapacityWait(cause: unknown): unknown { return capacityWaitFailure(this.#channel, cause) }

  readonly id: number
  readonly epoch: number
  readonly writer: SessionWriter
  readonly #channel: FrameChannel
  readonly #reader: ReadableStreamDefaultReader<Uint8Array>
  readonly #opener: EnvelopeOpener
  readonly #router: OperationRouter
  readonly #sessionId: Uint8Array<ArrayBuffer>
  readonly #onInputEnded: (lane: SessionLane, termination: LaneTermination) => Promise<void>
  readonly #onUnavailable: (lane: SessionLane) => void
  #available = true
  readonly #pumpTask: Promise<void>
  readonly #protocolTrace: ProtocolTraceSource | undefined
  #closed = false
  #termination: LaneTermination | undefined
  #closeTask: Promise<void> | undefined

  constructor(options: {
    readonly channel: FrameChannel
    readonly reader: ReadableStreamDefaultReader<Uint8Array>
    readonly keys: SessionKeys
    readonly descriptor: ShareDescriptor
    readonly laneId: number
    readonly laneEpoch: number
    readonly router: OperationRouter
    readonly onInputEnded: (lane: SessionLane, termination: LaneTermination) => Promise<void>
    readonly onUnavailable: (lane: SessionLane) => void
    readonly protocolTrace?: ProtocolTraceSource
  }) {
    this.#protocolTrace = options.protocolTrace
    this.id = options.laneId
    this.epoch = options.laneEpoch
    this.#channel = options.channel
    this.#reader = options.reader
    this.#router = options.router
    this.#sessionId = options.keys.protocolSessionId.slice()
    this.#onInputEnded = options.onInputEnded
    this.#onUnavailable = options.onUnavailable
    this.writer = new SessionWriter(
      options.channel,
      new EnvelopeSealer(options.keys.receiverToSenderKey, {
        shareInstance: options.descriptor.shareInstance,
        protocolSessionId: options.keys.protocolSessionId,
        laneId: options.laneId,
        laneEpoch: options.laneEpoch,
        direction: 0,
      }),
      {
        onFailure: reason => {
          const failure = new SessionRuntimeError('lane', 'Session lane delivery failed', { cause: reason })
          this.#recordFailure(failure)
          // A rejected send must not cancel the transport's accepted inbound prefix.
          if (!this.#channel.unavailable.aborted) this.#shutdown().catch(() => undefined)
        },
        observe: (message, transition, failure) => options.protocolTrace?.current?.({
          eventName: 'protocol_operation',
          transition,
          ...(failure === undefined ? {} : { failure }),
          requestKind: protocolMessageKindV1(message.kind),
          correlation: Object.freeze({
            protocolSessionId: createProtocolSessionIdentity(this.#sessionId),
            ...(message.operationId === undefined ? {} : {
              protocolOperationId: createProtocolOperationIdentity(message.operationId),
            }),
            lane: Object.freeze({ id: this.id, epoch: this.epoch }),
          }),
        }),
      },
    )
    this.#opener = new EnvelopeOpener(options.keys.senderToReceiverKey, {
      shareInstance: options.descriptor.shareInstance,
      protocolSessionId: options.keys.protocolSessionId,
      laneId: options.laneId,
      laneEpoch: options.laneEpoch,
      direction: 1,
    })
    this.#pumpTask = this.#pump()
  }

  get available(): boolean { return this.#available && !this.#channel.unavailable.aborted }
  get done(): Promise<void> { return this.#pumpTask }

  probeLiveness(options?: ChannelLivenessProbeOptions): void {
    if (!this.#closed) this.#channel.probeLiveness?.(options)
  }

  observeAvailability(): void {
    this.#channel.unavailable.addEventListener('abort', this.#withdraw, { once: true })
    if (this.#channel.unavailable.aborted) this.#withdraw()
  }

  readonly #withdraw = (): void => {
    if (!this.#available) return
    this.#available = false
    this.#onUnavailable(this)
  }

  close(reason: LaneCloseReason): Promise<void> {
    this.#termination ??= Object.freeze({ kind: 'closed', reason })
    return this.#shutdown()
  }

  #shutdown(): Promise<void> {
    if (!this.#closeTask) {
      const cancelInput = !this.#closed
      this.#closed = true
      // A synchronous withdrawal listener may re-enter close or request another retirement.
      this.#closeTask = Promise.resolve().then(() => this.#drain(cancelInput))
      if (cancelInput) {
        this.#withdraw()
        this.writer.fail(new SessionRuntimeError('lane', 'Session lane closed'))
      }
    }
    return this.#closeTask
  }

  async #drain(cancelInput: boolean): Promise<void> {
    if (cancelInput) {
      await this.#reader.cancel().catch(error => this.#observeCleanup(error, 'session.reader.cancel'))
    }
    try {
      this.#reader.releaseLock()
    } catch {
      // The reader pump may have observed the cancellation first.
    }
    try { await this.#channel.close() } catch (error) {
      this.#observeCleanup(error, 'session.channel.close')
      throw error
    }
    await this.#pumpTask
  }

  async #readFrame(): Promise<ReadableStreamReadResult<Uint8Array>> {
    try {
      return await this.#reader.read()
    } catch (cause) {
      // Read failure also rejects pending writes. Give them the same physical
      // failure boundary without reclassifying later authentication or parsing.
      const failure = new SessionRuntimeError('lane', 'Session lane receive failed', { cause })
      throw failure
    }
  }

  #recordFailure(failure: unknown): void {
    const kind = isFatalSessionFailure(failure) ? 'authenticated_failure' : 'physical_failure'
    observeProtocolFailure(this.#protocolTrace, failure, 'session.receive', {
      protocolSessionId: createProtocolSessionIdentity(this.#sessionId),
      lane: Object.freeze({ id: this.id, epoch: this.epoch }),
    }, { closed: this.#closed })
    // Cleanup must not overwrite an observed failure. Authentication still wins
    // when verification of an already-read frame finishes during local closure.
    if (this.#termination === undefined || kind === 'authenticated_failure') {
      this.#termination = Object.freeze({ kind, failure })
    }
  }

  #observeCleanup(error: unknown, operation: string): void {
    observeProtocolFailure(this.#protocolTrace, error, operation, {
      protocolSessionId: createProtocolSessionIdentity(this.#sessionId),
      lane: Object.freeze({ id: this.id, epoch: this.epoch }),
    }, { termination: this.#termination?.kind ?? 'unknown' })
  }

  async #pump(): Promise<void> {
    try {
      while (!this.#closed) {
        const result = await this.#readFrame()
        if (result.done) break
        const opened = await this.#opener.open(result.value)
        const message = decodeMessage(opened.plaintext)
        // Only the session opener can introduce a frame into the router.
        if (!message.data) validateSenderControlBody(message.kind, message.body)
        await this.#router.route(message, this.id, this.epoch)
      }
    } catch (error) {
      this.#recordFailure(error)
      this.writer.fail(error)
    } finally {
      if (this.#termination === undefined) {
        this.#recordFailure(new SessionRuntimeError('lane', 'Session lane receive stream ended unexpectedly'))
      }
      const termination = this.#termination!
      this.#closed = true
      this.#withdraw()
      this.writer.fail(termination.kind === 'closed'
        ? new SessionRuntimeError('lane', 'Session lane closed')
        : termination.failure)
      try {
        this.#reader.releaseLock()
      } catch {
        // Another close path may already have released the only reader.
      }
      this.#channel.unavailable.removeEventListener('abort', this.#withdraw)
      // Input settlement and transport cleanup have distinct owners. Observers
      // must not wait for a socket close handshake to withdraw work.
      const input = this.#onInputEnded(this, termination)
      const cleanup = this.#channel.close().catch(error => this.#observeCleanup(error, 'session.channel.close'))
      try { await input } finally { await cleanup }
    }
  }
}

function isFatalSessionFailure(failure: unknown): boolean {
  return failure instanceof EnvelopeError ||
    failure instanceof MessageError ||
    failure instanceof ProtocolViolationError ||
    (failure instanceof SessionRuntimeError && failure.scope === 'session')
}
