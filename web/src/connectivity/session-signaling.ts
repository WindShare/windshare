import type { PeerAttemptOrdinal } from '../session/peer-slots/slots'
import {
  type AttemptOrdinalCorrelation,
  type CandidateCounts,
  type ConnectivityTraceSource,
  type LaneIdentity,
} from './diagnostics'
import {
  MessageError,
  type SessionMessage,
  MESSAGE_KIND,
} from '../session/message'
import type { ReceiverSessionRuntime, SessionOperation } from '../session/runtime'
import {
  createPeerAttemptIdentity,
  createPeerPathIdentityValue,
  createProtocolOperationIdentity,
  type ProtocolOperationIdentity,
} from '../session/identities'
import {
  OPERATION_CANCEL_REASON,
  type OperationCancelReason,
  PeerSignalingRetired,
  SessionRuntimeError,
} from '../session/runtime-types'
import type { PeerOfferAttemptObserver } from './peer-offer'
import type { PeerAttemptFailure } from './peer-failure'
import {
  decodePeerAnswer,
  decodePeerCandidate,
  encodePeerCandidate,
  encodePeerOffer,
  samePeerBinding,
  type PeerBinding,
  SignalingCodecError,
} from './signaling-codec'
import {
  SIGNAL_KIND_ANSWER,
  SIGNAL_KIND_CANDIDATE,
  SIGNAL_KIND_OFFER,
  type ConnectivitySignal,
  type SignalingRoute,
} from './signaling'
import {
  AuthenticatedPeerOperationError,
  PeerProtocolError,
  SessionSignalingError,
} from './session-signaling-errors'
import { BrowserAttemptLifecycle } from './session-signaling-lifecycle'
import type { PeerProviderFact } from './peer-set/provider-facts'

export {
  AuthenticatedPeerOperationError,
  SessionSignalingError,
} from './session-signaling-errors'
export type { ConnectivityTraceSource } from './diagnostics'

/**
 * Projects one PeerConnection negotiation over a single authenticated operation.
 * Path and attempt identities live here so content/session scheduling never learns
 * provider or ICE policy, while every trickled candidate remains bound to the offer.
 */
export class SessionSignalingRoute implements SignalingRoute, PeerOfferAttemptObserver {
  readonly messages: ReadableStream<ConnectivitySignal>
  readonly #turnGrantId: Uint8Array<ArrayBuffer> | undefined
  readonly binding: PeerBinding
  readonly #session: ReceiverSessionRuntime
  readonly #controller: ReadableStreamDefaultController<ConnectivitySignal>
  readonly #attempt: BrowserAttemptLifecycle
  readonly #failureController = new AbortController()
  #operation: SessionOperation | undefined
  #failure: { readonly reason: unknown } | undefined
  #offerStarted = false
  #closed = false
  #answerSeen = false

  constructor(
    session: ReceiverSessionRuntime,
    binding: PeerBinding,
    trace?: ConnectivityTraceSource,
    correlation: AttemptOrdinalCorrelation = {
      waveOrdinal: 1,
      waveAttemptOrdinal: 1,
      sessionAttemptOrdinal: 1,
    },
    turnGrantId?: Uint8Array<ArrayBuffer>,
  ) {
    this.#turnGrantId = turnGrantId?.slice()
    this.#session = session
    this.binding = snapshotBinding(binding)
    let controller!: ReadableStreamDefaultController<ConnectivitySignal>
    this.messages = new ReadableStream<ConnectivitySignal>({
      start: (candidate) => {
        controller = candidate
      },
      cancel: (reason) => this.close(reason),
    })
    this.#controller = controller
    const attemptOrdinals = Object.freeze({ ...correlation })
    // Started is published only after construction can no longer strand a
    // partially initialized route without a terminal owner.
    this.#attempt = new BrowserAttemptLifecycle(
      () => Object.freeze({
        protocolSessionId: session.protocolSessionIdentity,
        peerPathId: createPeerPathIdentityValue(this.binding.peerPathId),
        attemptId: createPeerAttemptIdentity(this.binding.attemptId),
        ...attemptOrdinals,
      }),
      trace,
    )
  }

  async send(message: ConnectivitySignal, signal?: AbortSignal): Promise<void> {
    this.#requireOpen()
    signal?.throwIfAborted()
    if (message.kind === SIGNAL_KIND_OFFER) {
      await this.#startOffer(message.payload, signal)
      return
    }
    if (message.kind !== SIGNAL_KIND_CANDIDATE) {
      throw new SessionSignalingError(`Receiver cannot send signal kind ${message.kind}`)
    }
    const operation = this.#operation
    if (operation === undefined) {
      throw new SessionSignalingError('ICE candidate arrived before the peer offer operation')
    }
    const candidate = candidatePayload(message.payload)
    await this.#session.sendOperationMessage(
      operation,
      MESSAGE_KIND.peerCandidate,
      encodePeerCandidate({ ...this.binding, ...candidate }),
      signal === undefined ? {} : { signal },
    )
  }

  offerCreated(candidateCounts: CandidateCounts | (() => CandidateCounts)): void {
    this.#attempt.offerMilestone('offer-created', candidateCounts)
  }

  providerFact(fact: PeerProviderFact): void { this.#attempt.providerFact(fact) }

  offerSent(candidateCounts: CandidateCounts | (() => CandidateCounts)): void {
    this.#attempt.offerMilestone('offer-sent', candidateCounts)
  }

  answerReceived(candidateCounts: CandidateCounts | (() => CandidateCounts)): void {
    this.#attempt.offerMilestone('answer-received', candidateCounts)
  }

  dataChannelOpened(candidateCounts: CandidateCounts | (() => CandidateCounts)): void {
    this.#attempt.offerMilestone('datachannel-open', candidateCounts)
  }

  phaseDeadlineArmed(phase: 'negotiation' | 'admission', deadlineBudgetMs: number): void {
    this.#attempt.phaseDeadlineArmed(phase, deadlineBudgetMs)
  }

  phaseDeadlineExpired(phase: 'negotiation' | 'admission', deadlineBudgetMs: number): void {
    this.#attempt.phaseDeadlineExpired(phase, deadlineBudgetMs)
  }

  grantRequested(
    grantOperationId: ProtocolOperationIdentity,
    requestedLaneId: number,
  ): void {
    this.#attempt.grantRequested(grantOperationId, requestedLaneId)
  }

  grantMilestone(
    stage: 'grant-received' | 'lane-hello-sent' | 'admission-response-received' |
      'lane-attached' | 'admitted',
    grantOperationId: ProtocolOperationIdentity,
    lane: LaneIdentity,
  ): void {
    this.#attempt.grantMilestone(stage, grantOperationId, lane)
  }

  admissionResponseSettled(
    grantOperationId: ProtocolOperationIdentity,
    lane: LaneIdentity,
    settlement:
      | { readonly disposition: 'accepted' }
      | {
          readonly disposition: 'rejected'
          readonly rejectionCode: number
          readonly retryAfterMilliseconds: number
        },
  ): void {
    this.#attempt.admissionResponseSettled(grantOperationId, lane, settlement)
  }

  /** Admission observes this independently of optional evidence consumers. */
  get attemptFailureSignal(): AbortSignal {
    return this.#failureController.signal
  }

  throwIfAttemptFailed(): void {
    if (this.#failure !== undefined) throw this.#failure.reason
  }

  failAttempt(failure: PeerAttemptFailure): void {
    this.#attempt.failed(failure)
  }

  close(
    cause: unknown = new DOMException('Peer signaling route closed', 'AbortError'),
  ): Promise<void> {
    return this.#end(cause, OPERATION_CANCEL_REASON.superseded)
  }

  retireAdmitted(): Promise<void> {
    return this.#end(new PeerSignalingRetired(), OPERATION_CANCEL_REASON.admitted)
  }

  async #end(cause: unknown, protocolReason: OperationCancelReason): Promise<void> {
    if (this.#closed) return
    this.#closed = true
    const operation = this.#operation
    this.#operation = undefined
    if (operation !== undefined) {
      await this.#session.cancelOperation(operation, {
        protocolReason,
        cause,
      }).catch(() => undefined)
    }
    try {
      this.#controller.close()
    } catch {
      // A consumer-originated cancellation already owns stream settlement.
    }
  }

  async #startOffer(payload: unknown, signal?: AbortSignal): Promise<void> {
    if (this.#offerStarted) throw new SessionSignalingError('Peer offer was sent more than once')
    this.#offerStarted = true
    const sdp = descriptionPayload(payload, SIGNAL_KIND_OFFER)
    try {
      const operation = await this.#session.beginOperation(
        MESSAGE_KIND.peerOffer,
        encodePeerOffer({ ...this.binding, sdp, ...(this.#turnGrantId === undefined ? {} : { turnGrantId: this.#turnGrantId }) }),
        signal === undefined ? {} : { signal },
      )
      if (this.#closed) {
        await this.#session.cancelOperation(operation, {
          protocolReason: OPERATION_CANCEL_REASON.superseded,
          cause: new DOMException('Peer signaling route closed before offer startup', 'AbortError'),
        }).catch(() => undefined)
        return
      }
      this.#operation = operation
      this.#attempt.setOfferOperationId(createProtocolOperationIdentity(operation.id))
      this.#pump(operation).catch(() => undefined)
    } catch (error) {
      this.#fail(error)
      throw error
    }
  }

  async #pump(operation: SessionOperation): Promise<void> {
    try {
      while (!this.#closed && this.#operation === operation) {
        await this.#acceptSenderMessage(await operation.next())
      }
    } catch (error) {
      this.#handlePumpFailure(error)
    }
  }

  async #acceptSenderMessage(message: SessionMessage): Promise<void> {
    if (message.kind === MESSAGE_KIND.operationError) {
      const protocolFailure = this.#session.authenticatedReceivedProtocolError(message)
      if (protocolFailure.content.scope !== 'peer') {
        throw new PeerProtocolError('Peer operation received an error from another scope')
      }
      throw new AuthenticatedPeerOperationError(protocolFailure)
    }
    if (message.kind === MESSAGE_KIND.peerAnswer) {
      if (this.#answerSeen) throw new PeerProtocolError('Sender sent more than one peer answer')
      const answer = decodePeerAnswer(message.body)
      this.#requireBinding(answer)
      this.#answerSeen = true
      this.#controller.enqueue({
        kind: SIGNAL_KIND_ANSWER,
        payload: { type: SIGNAL_KIND_ANSWER, sdp: answer.sdp },
      })
      return
    }
    if (message.kind !== MESSAGE_KIND.peerCandidate) {
      throw new PeerProtocolError('Peer operation delivered an unexpected response')
    }
    const candidate = decodePeerCandidate(message.body)
    this.#requireBinding(candidate)
    if (this.#closed) return
    this.#controller.enqueue({
      kind: SIGNAL_KIND_CANDIDATE,
      payload: {
        candidate: candidate.candidate,
        sdpMid: candidate.sdpMid,
        sdpMLineIndex: candidate.sdpMLineIndex,
        usernameFragment: candidate.usernameFragment,
      },
    })
  }

  #handlePumpFailure(error: unknown): void {
    if (this.#closed) return
    if (
      error instanceof PeerProtocolError ||
      error instanceof SignalingCodecError ||
      error instanceof MessageError ||
      (error instanceof SessionRuntimeError && error.scope === 'session')
    ) {
      this.#session.close().catch(() => undefined)
      this.#fail(
        new SessionRuntimeError(
          'session',
          'Authenticated peer signaling violated its operation binding',
          { cause: error },
        ),
      )
      return
    }
    this.#fail(error)
  }

  #requireBinding(candidate: PeerBinding): void {
    if (!samePeerBinding(candidate, this.binding)) {
      throw new PeerProtocolError('Sender signal changed peer path or attempt identity')
    }
  }

  #fail(reason: unknown): void {
    if (this.#closed) return
    this.#closed = true
    this.#failure = Object.freeze({ reason })
    this.#failureController.abort(reason)
    const operation = this.#operation
    this.#operation = undefined
    operation?.cancel(reason)
    try {
      this.#controller.error(reason)
    } catch {
      // The stream consumer may already have released the signaling route.
    }
  }

  #requireOpen(): void {
    if (this.#closed) throw new SessionSignalingError('Peer signaling route is closed')
  }

}

export function createPeerBinding(
  ordinal: PeerAttemptOrdinal & { readonly purpose?: import('./signaling-codec').ConnectionPurpose },
  randomBytes: (length: number) => Uint8Array = secureRandomBytes,
): PeerBinding {
  return createPeerBindingForPath(createPeerPathIdentity(randomBytes), ordinal, randomBytes)
}

export function createPeerPathIdentity(
  randomBytes: (length: number) => Uint8Array = secureRandomBytes,
): Uint8Array<ArrayBuffer> {
  return nonzeroIdentity(randomBytes)
}

export function createPeerBindingForPath(
  peerPathId: Uint8Array,
  ordinal: PeerAttemptOrdinal & { readonly purpose?: import('./signaling-codec').ConnectionPurpose },
  randomBytes: (length: number) => Uint8Array = secureRandomBytes,
): PeerBinding {
  if (peerPathId.byteLength !== 16 || !peerPathId.some((item) => item !== 0)) {
    throw new SessionSignalingError('Peer path identity must be a nonzero 16-byte value')
  }
  return Object.freeze({
    peerPathId: peerPathId.slice(),
    attemptId: nonzeroIdentity(randomBytes),
    peerSlot: ordinal.peerSlot,
    attemptSequence: ordinal.attemptSequence,
    purpose: ordinal.purpose ?? 'initial',
  })
}

function descriptionPayload(payload: unknown, expectedType: 'offer'): string {
  if (
    typeof payload !== 'object' || payload === null ||
    !('type' in payload) || payload.type !== expectedType ||
    !('sdp' in payload) || typeof payload.sdp !== 'string'
  ) {
    throw new SessionSignalingError('Peer offer payload is malformed')
  }
  return payload.sdp
}

function candidatePayload(payload: unknown): {
  readonly candidate: string
  readonly sdpMid: string | null
  readonly sdpMLineIndex: number | null
  readonly usernameFragment: string | null
} {
  if (
    typeof payload !== 'object' || payload === null ||
    !('candidate' in payload) || typeof payload.candidate !== 'string'
  ) {
    throw new SessionSignalingError('ICE candidate payload is malformed')
  }
  return Object.freeze({
    candidate: payload.candidate,
    sdpMid: optionalStringProperty(payload, 'sdpMid'),
    sdpMLineIndex: optionalNumberProperty(payload, 'sdpMLineIndex'),
    usernameFragment: optionalStringProperty(payload, 'usernameFragment'),
  })
}

function optionalStringProperty(value: object, key: string): string | null {
  if (!(key in value) || value[key as keyof typeof value] === undefined) return null
  const candidate = value[key as keyof typeof value]
  if (candidate !== null && typeof candidate !== 'string') {
    throw new SessionSignalingError(`${key} must be text or null`)
  }
  return candidate as string | null
}

function optionalNumberProperty(value: object, key: string): number | null {
  if (!(key in value) || value[key as keyof typeof value] === undefined) return null
  const candidate = value[key as keyof typeof value]
  if (candidate !== null && typeof candidate !== 'number') {
    throw new SessionSignalingError(`${key} must be a number or null`)
  }
  return candidate as number | null
}

function snapshotBinding(binding: PeerBinding): PeerBinding {
  if (
    binding.peerPathId.byteLength !== 16 || binding.attemptId.byteLength !== 16 ||
    !binding.peerPathId.some((item) => item !== 0) ||
    !binding.attemptId.some((item) => item !== 0)
  ) {
    throw new SessionSignalingError('Peer path and attempt IDs must be nonzero 16-byte identities')
  }
  return Object.freeze({
    peerPathId: binding.peerPathId.slice(),
    attemptId: binding.attemptId.slice(),
    attemptSequence: binding.attemptSequence,
    purpose: binding.purpose,
    peerSlot: binding.peerSlot,
  })
}

function nonzeroIdentity(randomBytes: (length: number) => Uint8Array): Uint8Array<ArrayBuffer> {
  for (let attempt = 0; attempt < 4; attempt += 1) {
    const value = randomBytes(16)
    if (value.byteLength === 16 && value.some((item) => item !== 0)) return value.slice()
  }
  throw new SessionSignalingError('Random source did not produce a peer identity')
}

function secureRandomBytes(length: number): Uint8Array<ArrayBuffer> {
  const result = new Uint8Array(length)
  globalThis.crypto.getRandomValues(result)
  return result
}
