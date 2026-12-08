import { vi } from 'vitest'
import { FileGeometry } from '../../src/content/geometry'
import { LaneSet, type BlockDemand, type BlockLane } from '../../src/content/lane-set'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import { createReceivedProtocolError, type ReceivedProtocolError } from '../../src/session/diagnostics'
import type {
  CandidateCounts,
  PeerAttemptTraceEvent,
  PeerRecoveryTraceEvent,
} from '../../src/connectivity/diagnostics'
import type {
  OfferChannelFactory,
  PeerOfferAttemptObserver,
} from '../../src/connectivity/peer-offer'
import type { PeerChannel } from '../../src/connectivity/peer-channel'
import { PeerTabAdmission } from '../../src/connectivity/peer-set/tab-admission'
import { SIGNAL_KIND_OFFER } from '../../src/connectivity/signaling'
import { decodePeerPathControl } from '../../src/protocol/peer-path-control'
import {
  AuthenticatedPeerOperationError,
  SessionSignalingRoute,
} from '../../src/connectivity/session-signaling'
import {
  type ContentLaneAdmissionObservation,
  type ContentLaneDetachmentObservation,
  ReceiverConnectivity,
} from '../../src/connectivity/receiver-policy'
import type { SessionMessage } from '../../src/session/message'
import type {
  ReceiverSessionRuntime,
  SessionOperation,
} from '../../src/session/runtime'
import {
  createProtocolOperationIdentity,
  createProtocolSessionIdentity,
} from '../../src/session/identities'
import type {
  LaneChange,
  OperationCancellation,
} from '../../src/session/runtime-types'
import type {
  PeerRecoveryClock,
  PeerRecoveryDependencies,
} from '../../src/connectivity/peer-set/path'

export class FakeSession {
  readonly sendTURNControl = vi.fn(async () => undefined)
  subscribeTURNControls(): () => void { return () => undefined }
  subscribePeerPathControls(): () => void { return () => undefined }
  readonly pathControls: ReturnType<typeof decodePeerPathControl>[] = []
  async sendPeerPathControl(body: Uint8Array): Promise<void> {
    this.pathControls.push(decodePeerPathControl(body))
  }
  readonly initialLaneId = 1
  readonly keys = Object.freeze({
    protocolSessionId: identity(90),
    initialLaneEpoch: 0,
  })
  readonly protocolSessionIdentity = createProtocolSessionIdentity(this.keys.protocolSessionId)
  readonly protocolFailures: ReceivedProtocolError[] = []
  readonly #ids = new Set([this.initialLaneId])
  readonly #listeners = new Set<(change: LaneChange) => void>()
  attachGate: Promise<void> | undefined
  attachIgnoresSignal = false
  attachCalls = 0
  grantGate: Promise<void> | undefined
  grantCalls = 0
  readonly requestedLaneIds: number[] = []
  #peerOperation: ControlledSessionOperation | undefined
  #nextGrantOperationIdentity = 40
  #nextPeerOperationIdentity = 80
  #nextLaneId = 2
  readonly #releasedLaneIds: number[] = []
  readonly #laneEpochs = new Map<number, number>()
  closeCalls = 0

  availableLaneIds(): readonly number[] {
    return [...this.#ids]
  }

  subscribeLaneChanges(listener: (change: LaneChange) => void): () => void {
    this.#listeners.add(listener)
    return () => this.#listeners.delete(listener)
  }

  async requestLaneGrant(
    requestedLaneId: number,
    options: { readonly signal?: AbortSignal } = {},
  ) {
    this.grantCalls += 1
    this.requestedLaneIds.push(requestedLaneId)
    const laneId = requestedLaneId === 0 ? this.#releasedLaneIds.shift() ?? this.#nextLaneId++ : requestedLaneId
    const laneEpoch = (this.#laneEpochs.get(laneId) ?? 0) + 1
    this.#laneEpochs.set(laneId, laneEpoch)
    const operationIdentity = BigInt(this.#nextGrantOperationIdentity++)
    await awaitOptionalGate(this.grantGate, options.signal)
    const grant = {
      laneId,
      laneEpoch,
      grantOperationId: operationIdentity,
      attachNonce: identity(this.#nextGrantOperationIdentity + 40),
    }
    return grant
  }

  async adoptGrantedLane(
    _peer: PeerChannel,
    grant: {
      readonly laneId: number
      readonly laneEpoch: number
      readonly grantOperationId: bigint
    },
    options: { readonly signal?: AbortSignal } = {},
  ) {
    this.attachCalls += 1
    const correlation = {
      grantOperationId: createProtocolOperationIdentity(grant.grantOperationId),
      laneId: grant.laneId,
      laneEpoch: grant.laneEpoch,
    }
    if (this.attachIgnoresSignal) {
      await this.attachGate
    } else {
      await awaitOptionalGate(this.attachGate, options.signal)
      options.signal?.throwIfAborted()
    }
    this.#ids.add(grant.laneId)
    const change: LaneChange = {
      type: 'attached',
      laneId: grant.laneId,
      laneEpoch: grant.laneEpoch,
    }
    for (const listener of this.#listeners) listener(change)
    return Object.freeze({
      ...correlation,
      disposition: 'accepted' as const,
      installation: 'installed' as const,
    })
  }

  async beginOperation(): Promise<SessionOperation> {
    const operation = new ControlledSessionOperation(BigInt(this.#nextPeerOperationIdentity++))
    this.#peerOperation = operation
    return operation as unknown as SessionOperation
  }

  async sendOperationMessage(): Promise<void> {}

  async cancelOperation(
    operation: SessionOperation,
    cancellation: OperationCancellation,
  ): Promise<void> {
    operation.cancel(cancellation.cause)
  }

  operationCorrelation(operation: SessionOperation) {
    return Object.freeze({
      protocolSessionId: this.protocolSessionIdentity,
      protocolOperationId: createProtocolOperationIdentity(operation.id),
      lane: Object.freeze({ id: this.initialLaneId, epoch: this.keys.initialLaneEpoch }),
    })
  }

  recordReceivedProtocolError(failure: ReceivedProtocolError): void {
    this.protocolFailures.push(failure)
  }

  async retireLane(laneId: number, laneEpoch: number): Promise<void> {
    if (this.#ids.has(laneId) && this.#laneEpochs.get(laneId) === laneEpoch) this.detach(laneId)
  }

  async close(): Promise<void> {
    this.closeCalls += 1
  }

  failPeerOperation(reason: unknown): void {
    if (this.#peerOperation === undefined) throw new Error('peer operation is not active')
    this.#peerOperation.fail(reason)
  }

  detach(laneId: number): void {
    if (this.#ids.delete(laneId)) this.#releasedLaneIds.push(laneId)
    const change: LaneChange = { type: 'detached', laneId, laneEpoch: this.#laneEpochs.get(laneId) ?? 1 }
    for (const listener of this.#listeners) listener(change)
  }
}

class ControlledSessionOperation {
  readonly id: bigint
  readonly #message = deferred<SessionMessage>()

  constructor(id: bigint) {
    this.id = id
  }

  next(): Promise<SessionMessage> {
    return this.#message.promise
  }

  fail(reason: unknown): void {
    this.#message.reject(reason)
  }

  cancel(reason: unknown): void {
    this.#message.reject(reason)
  }
}

class FakeLane implements BlockLane {
  readonly id: number

  constructor(id: number) {
    this.id = id
  }

  fetchBlock(input: BlockDemand): Promise<BlockRecord> {
    return Promise.resolve({
      descriptor: input.descriptor,
      localBlockIndex: input.localBlockIndex,
      data: Uint8Array.of(this.id),
    })
  }
}

export class PendingOffers implements OfferChannelFactory {
  calls = 0
  aborts = 0
  readonly #onOffer: () => void

  constructor(onOffer: () => void = () => undefined) {
    this.#onOffer = onOffer
  }

  offer(_route: Parameters<OfferChannelFactory['offer']>[0], signal: AbortSignal): Promise<PeerChannel> {
    this.calls += 1
    this.#onOffer()
    return new Promise((_resolve, reject) => {
      const abort = () => {
        this.aborts += 1
        reject(signal.reason)
      }
      signal.addEventListener('abort', abort, { once: true })
      if (signal.aborted) abort()
    })
  }
}

export class SuccessfulOffers implements OfferChannelFactory {
  calls = 0

  async offer(
    route: Parameters<OfferChannelFactory['offer']>[0],
    signal: AbortSignal,
    observer?: PeerOfferAttemptObserver,
  ): Promise<PeerChannel> {
    this.calls += 1
    await completeSuccessfulSignaling(route, signal, observer)
    observer?.dataChannelOpened(CANDIDATE_COUNTS)
    return fakePeer()
  }
}

export class GatedDetachedPeerCleanupOffers implements OfferChannelFactory {
  calls = 0
  peerCloseCalls = 0
  routeRetireCalls = 0
  readonly #peerCloseGate = deferred<void>()
  readonly #routeRetireGate = deferred<void>()

  async offer(
    route: Parameters<OfferChannelFactory['offer']>[0],
    signal: AbortSignal,
    observer?: PeerOfferAttemptObserver,
  ): Promise<PeerChannel> {
    this.calls += 1
    if (this.calls > 1) return pendingPeer(signal)
    await completeSuccessfulSignaling(route, signal, observer)
    observer?.dataChannelOpened(CANDIDATE_COUNTS)
    if (!(route instanceof SessionSignalingRoute)) {
      throw new Error('Expected the receiver connectivity signaling route')
    }
    const retireRoute = route.retireAdmitted.bind(route)
    route.retireAdmitted = async () => {
      this.routeRetireCalls += 1
      await this.#routeRetireGate.promise
      await retireRoute()
    }
    return {
      ...fakePeer(),
      close: async () => {
        this.peerCloseCalls += 1
        await this.#peerCloseGate.promise
      },
    }
  }

  releasePeerClose(): void {
    this.#peerCloseGate.resolve()
  }

  releaseRouteRetire(): void {
    this.#routeRetireGate.resolve()
  }
}

export const CANDIDATE_COUNTS: CandidateCounts = Object.freeze({
  localEmitted: 1,
  remoteAccepted: 1,
})

export async function completeSuccessfulSignaling(
  route: Parameters<OfferChannelFactory['offer']>[0],
  signal: AbortSignal,
  observer?: PeerOfferAttemptObserver,
): Promise<void> {
  observer?.offerCreated(CANDIDATE_COUNTS)
  await route.send({
    kind: SIGNAL_KIND_OFFER,
    payload: { type: SIGNAL_KIND_OFFER, sdp: 'v=0\r\ns=test-offer\r\n' },
  }, signal)
  observer?.offerSent(CANDIDATE_COUNTS)
  observer?.answerReceived(CANDIDATE_COUNTS)
}

export class DeferredSuccessfulOffers implements OfferChannelFactory {
  calls = 0
  readonly #peer = deferred<PeerChannel>()

  async offer(
    route: Parameters<OfferChannelFactory['offer']>[0],
    signal: AbortSignal,
    observer?: PeerOfferAttemptObserver,
  ): Promise<PeerChannel> {
    this.calls += 1
    await completeSuccessfulSignaling(route, signal, observer)
    const peer = await this.#peer.promise
    observer?.dataChannelOpened(CANDIDATE_COUNTS)
    return peer
  }

  succeed(): void {
    this.#peer.resolve(fakePeer())
  }
}

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

export function authenticatedPeerFailure(code: number): AuthenticatedPeerOperationError {
  return new AuthenticatedPeerOperationError(createReceivedProtocolError({
    requestKind: 'peer_offer', correlation: Object.freeze({
      protocolSessionId: createProtocolSessionIdentity(identity(90)),
      protocolOperationId: createProtocolOperationIdentity(80n),
    }), content: {
      scope: 'peer', code: code, retryable: false,
    },
  }))
}

export function fakePeer(): PeerChannel {
  return {
    pathRoute: 'direct',
    state: 'open',
    unavailable: new AbortController().signal,
    frames: new ReadableStream<Uint8Array>(),
    opened: Promise.resolve(),
    done: Promise.resolve(),
    reason: undefined,
    send: async () => undefined,
    sendTerminal: async () => undefined,
    close: async () => undefined,
  }
}

export function pendingPeer(signal: AbortSignal): Promise<PeerChannel> {
  return new Promise((_resolve, reject) => {
    const abort = () => reject(signal.reason)
    signal.addEventListener('abort', abort, { once: true })
    if (signal.aborted) abort()
  })
}

export function deferred<T>(): {
  readonly promise: Promise<T>
  readonly resolve: (value: T) => void
  readonly reject: (reason: unknown) => void
} {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((accept, decline) => {
    resolve = accept
    reject = decline
  })
  return { promise, resolve, reject }
}

async function awaitOptionalGate(
  gate: Promise<void> | undefined,
  signal: AbortSignal | undefined,
): Promise<void> {
  signal?.throwIfAborted()
  if (gate === undefined) return
  if (signal === undefined) {
    await gate
    return
  }
  await new Promise<void>((resolve, reject) => {
    const abort = () => reject(signal.reason)
    signal.addEventListener('abort', abort, { once: true })
    gate.then(
      () => {
        signal.removeEventListener('abort', abort)
        resolve()
      },
      (error: unknown) => {
        signal.removeEventListener('abort', abort)
        reject(error)
      },
    )
  })
}

export function fixture(
  offers: OfferChannelFactory,
  onContentLaneAdmitted?: (observation: ContentLaneAdmissionObservation) => void,
  options: {
    readonly policy?: 'auto' | 'relay-only' | 'p2p-only'
    readonly nativePeerUsable?: () => boolean
    readonly attemptTraceObserver?: (event: PeerAttemptTraceEvent) => void
    readonly recoveryTraceObserver?: (event: PeerRecoveryTraceEvent) => void
    readonly randomBytes?: (length: number) => Uint8Array
    readonly onContentLaneDetached?: (observation: ContentLaneDetachmentObservation) => void
    readonly peerRecovery?: PeerRecoveryDependencies
  } = {},
) {
  const session = new FakeSession()
  const lanes = new LaneSet()
  const errors: unknown[] = []
  let identitySeed = 7
  const connectivity = new ReceiverConnectivity({
    ...(options.policy === undefined ? {} : { policy: options.policy }),
    session: session as unknown as ReceiverSessionRuntime,
    lanes,
    createBlockLane: ({ laneId }) => new FakeLane(laneId),
    offers,
    randomBytes: options.randomBytes ?? ((length) => new Uint8Array(length).fill(identitySeed++)),
    nativePeerUsable: options.nativePeerUsable ?? (() => true),
    ...(options.attemptTraceObserver === undefined && options.recoveryTraceObserver === undefined
      ? {}
      : {
          connectivityTrace: {
            current: (event) => {
              if (event.eventName === 'peer_attempt') options.attemptTraceObserver?.(event)
              else options.recoveryTraceObserver?.(event)
            },
          },
        }),
    ...(options.onContentLaneDetached === undefined
      ? {}
      : { onContentLaneDetached: options.onContentLaneDetached }),
    peerRecovery: { tabAdmission: new PeerTabAdmission(), turnTabAdmission: new PeerTabAdmission(), ...options.peerRecovery },
    ...(onContentLaneAdmitted === undefined ? {} : { onContentLaneAdmitted }),
  })
  return { connectivity, errors, lanes, session }
}

export function mockNetworkDemand(lanes: LaneSet, clock: ManualRecoveryClock, remainingKnown = true) {
  return vi.spyOn(lanes, 'schedulingDemand').mockImplementation(() => ({
    queuedBytes: 100, queuedBlocks: 10, networkWaitingBytes: 100, capacityWaitingBytes: 0,
    inFlightBytes: 100, unfinishedBytes: 100, usefulBytes: clock.now(), outputBytes: clock.now(),
    remainingBytes: 1_000_000, remainingKnown,
  }))
}

export async function turn(): Promise<void> {
  for (let index = 0; index < 20; index += 1) await Promise.resolve()
}

export async function waitForMicrotaskCondition(
  description: string,
  condition: () => boolean,
): Promise<void> {
  for (let index = 0; index < 100; index += 1) {
    if (condition()) return
    await Promise.resolve()
  }
  throw new Error(`Timed out waiting for ${description}`)
}

export class ManualRecoveryClock implements PeerRecoveryClock {
  #now = 0
  readonly #pending = new Set<{
    readonly deadline: number
    readonly resolve: () => void
    readonly reject: (reason: unknown) => void
    readonly signal: AbortSignal
    readonly aborted: () => void
  }>()

  now(): number {
    return this.#now
  }

  sleep(milliseconds: number, signal: AbortSignal): Promise<void> {
    if (signal.aborted) return Promise.reject(signal.reason)
    return new Promise((resolve, reject) => {
      const pending = {
        deadline: this.#now + milliseconds,
        resolve,
        reject,
        signal,
        aborted: () => {
          this.#pending.delete(pending)
          reject(signal.reason)
        },
      }
      signal.addEventListener('abort', pending.aborted, { once: true })
      this.#pending.add(pending)
    })
  }

  async advance(milliseconds: number): Promise<void> {
    this.#now += milliseconds
    for (const pending of [...this.#pending]) {
      if (pending.deadline > this.#now) continue
      this.#pending.delete(pending)
      pending.signal.removeEventListener('abort', pending.aborted)
      pending.resolve()
    }
    await turn()
  }
}

const RELAY_DESCRIPTOR: FileRevisionDescriptor = Object.freeze({
  shareInstance: identity(51),
  shareInstanceId: 'share',
  fileId: identity(52),
  fileIdText: 'file',
  fileRevision: identity(53),
  fileRevisionText: 'revision',
  exactSize: 1n,
  geometry: new FileGeometry(1n, 1n),
})

export function relayDemand(): BlockDemand {
  return {
    descriptor: RELAY_DESCRIPTOR,
    leaseId: identity(54),
    localBlockIndex: 0n,
  }
}
