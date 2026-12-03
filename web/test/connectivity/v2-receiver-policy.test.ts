import { afterEach, describe, expect, it, vi } from 'vitest'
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
import { CandidateLimitExceededError, PeerNegotiationError } from '../../src/connectivity/errors'
import { PeerSlotPool } from '../../src/session/peer-slots/slots'
import { PeerTabAdmission } from '../../src/connectivity/peer-set/tab-admission'
import { SIGNAL_KIND_OFFER } from '../../src/connectivity/signaling'
import { decodePeerPathControl, PEER_PATH_CONTROL_KIND } from '../../src/protocol/peer-path-control'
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
import { createPeerRecoveryPolicy } from '../../src/connectivity/peer-set/contract'
import type {
  PeerRecoveryClock,
  PeerRecoveryDependencies,
} from '../../src/connectivity/peer-set/path'

describe('content path policy authority', () => {
  it.each(['no-aggregate-gain', 'sampling-work-unavailable', 'sampling-work-unsettled'])(
    'retires an optional path for %s without ending the download', async reason => {
    const clock = new ManualRecoveryClock()
    const offers = new SuccessfulOffers()
    const events: PeerRecoveryTraceEvent[] = []
    const { connectivity, lanes, session } = fixture(offers, undefined, {
      policy: 'p2p-only', peerRecovery: { clock }, recoveryTraceObserver: event => events.push(event),
    })
    const retire = vi.spyOn(session, 'retireLane')
    const stopSampling = vi.spyOn(lanes, 'stopSampling')
    const sampleLane = vi.spyOn(lanes, 'sampleLane')
    mockNetworkDemand(lanes, clock)
    const activation = connectivity.begin('download')
    await waitForMicrotaskCondition('initial path', () => lanes.eligibleSize(activation.routes) === 1)
    await turn()
    for (let second = 0; second < 4; second++) await clock.advance(1000)
    await waitForMicrotaskCondition('optional path', () => lanes.eligibleSize(activation.routes) === 2)
    for (let second = 0; second < 4; second++) await clock.advance(1000)
    expect(lanes.eligibleSize(activation.routes)).toBe(2)
    const sample = events.find(event => event.stage === 'parallelism' && event.action === 'sample')
    if (sample?.stage !== 'parallelism' || sample.trialPath === undefined) throw new Error('Missing bound sample')
    const readEvidence = lanes.samplingEvidence.bind(lanes)
    vi.spyOn(lanes, 'samplingEvidence').mockImplementation((id, epoch) => {
      const evidence = readEvidence(id, epoch)
      if (reason === 'sampling-work-unavailable' || evidence === undefined || id !== sample.trialPath!.laneId) return evidence
      if (reason === 'sampling-work-unsettled') return { ...evidence, offeredBytes: 1024 * 1024, busyMilliseconds: 450 }
      return { ...evidence, offeredBytes: 8 * 1024 * 1024, settledBytes: 8 * 1024 * 1024,
        completedBytes: 8 * 1024 * 1024, completedAttempts: 8, busyMilliseconds: 1000 }
    })
    for (let second = 0; second < (reason === 'no-aggregate-gain' ? 3 : 10); second++) await clock.advance(1000)
    if (reason === 'sampling-work-unsettled') {
      expect(lanes.eligibleSize(activation.routes)).toBe(2)
      expect(stopSampling).toHaveBeenCalledWith(sample.trialPath.laneId, sample.trialPath.laneEpoch)
      expect(sampleLane).toHaveBeenCalledTimes(1)
      expect(retire).not.toHaveBeenCalledWith(sample.trialPath.laneId, sample.trialPath.laneEpoch)
      expect(events).toContainEqual(expect.objectContaining({ stage: 'parallelism', action: 'settle' }))
      for (let second = 0; second < 12; second++) await clock.advance(1000)
    }
    await waitForMicrotaskCondition('unhelpful path retired', () => lanes.eligibleSize(activation.routes) === 1)
    expect(activation.routes.active).toBe(true)
    expect(events).toContainEqual(expect.objectContaining({ stage: 'parallelism', action: 'retire', reason }))
    expect(retire).toHaveBeenCalledWith(sample.trialPath.laneId, sample.trialPath.laneEpoch)
    expect(offers.calls).toBe(2)
    expect(session.sendTURNControl).not.toHaveBeenCalled()
    await connectivity.close()
  })

  it('contains an optional connection failure while the essential path remains usable', async () => {
    const clock = new ManualRecoveryClock()
    let calls = 0
    const { connectivity, lanes } = fixture({
      offer: async (route, signal, observer) => {
        calls++
        if (calls > 1) throw new PeerNegotiationError('optional transport failed')
        await completeSuccessfulSignaling(route, signal, observer)
        observer?.dataChannelOpened(CANDIDATE_COUNTS)
        return fakePeer()
      },
    }, undefined, { policy: 'p2p-only', peerRecovery: { clock } })
    mockNetworkDemand(lanes, clock, false)
    const activation = connectivity.begin('download')
    await waitForMicrotaskCondition('initial path', () => lanes.eligibleSize(activation.routes) === 1)
    await turn()
    for (let second = 0; second < 10; second++) await clock.advance(1000)
    expect(calls).toBe(2)
    expect(lanes.eligibleSize(activation.routes)).toBe(1)
    expect(activation.routes.active).toBe(true)
    await connectivity.close()
  })

  it('keeps sampling when an optional direct path cannot lease a negotiation slot', async () => {
    const clock = new ManualRecoveryClock(), offers = new SuccessfulOffers()
    const { connectivity, lanes } = fixture(offers, undefined, { policy: 'p2p-only', peerRecovery: { clock } })
    const samples = mockNetworkDemand(lanes, clock)
    const active = connectivity.begin('download')
    await waitForMicrotaskCondition('direct path', () => lanes.eligibleSize(active.routes) === 1)
    await turn()
    const acquire = vi.spyOn(PeerSlotPool.prototype, 'tryAcquire').mockReturnValueOnce(undefined)
    try {
      for (let i = 0; i < 5; i++) await clock.advance(1000)
      expect(acquire).toHaveBeenCalledTimes(1)
      expect(offers.calls).toBe(1)
      for (let i = 0; i < 20; i++) await clock.advance(1000)
      expect(samples.mock.calls.length).toBeGreaterThan(20)
      expect(offers.calls).toBe(2)
    } finally {
      acquire.mockRestore()
      await connectivity.close()
    }
  })

  it('terminates p2p-only within one wave despite repeated network notices during ICE', async () => {
    const clock = new ManualRecoveryClock()
    let notice = () => undefined as void
    let rejectFirst!: (reason: unknown) => void
    let attempts = 0
    const events: PeerRecoveryTraceEvent[] = []
    const { connectivity } = fixture({
      offer: async () => {
        attempts++
        if (attempts === 1) return new Promise<PeerChannel>((_resolve, reject) => { rejectFirst = reject })
        throw new PeerNegotiationError('temporary loss')
      },
    }, undefined, { policy: 'p2p-only', recoveryTraceObserver: (event) => events.push(event),
      peerRecovery: { clock, random: () => 1,
        rearmSource: { subscribe: (listener) => { notice = listener; return () => undefined } },
        policy: createPeerRecoveryPolicy({ retryInitialBackoffMilliseconds: 1, retryBackoffMaximumMilliseconds: 1 }),
      },
    })
    const activation = connectivity.begin('download')
    await waitForMicrotaskCondition('initial ICE', () => attempts === 1)
    for (let index = 0; index < 5; index++) { await clock.advance(1); notice() }
    expect(attempts).toBe(1)
    rejectFirst(new PeerNegotiationError('temporary loss'))
    await waitForMicrotaskCondition('first retry', () => events.filter((event) => event.stage === 'backoff-scheduled').length === 1)
    await clock.advance(1)
    await waitForMicrotaskCondition('second retry', () => events.filter((event) => event.stage === 'backoff-scheduled').length === 2)
    await clock.advance(1)
    await waitForMicrotaskCondition('bounded p2p-only failure', () => !activation.routes.active)
    expect(attempts).toBe(3)
    expect(events.filter((event) => event.stage === 'wave-started')).toHaveLength(1)
    activation.close()
    await connectivity.close()
  })

  it('retires a direct lane synchronously when its selected pair is lost', async () => {
    let calls = 0
    const listeners = new Set<(route: 'direct' | undefined) => void>()
    const close = vi.fn(async () => undefined)
    const { connectivity, lanes } = fixture({
      offer: async (route, signal, observer) => {
        calls += 1
        if (calls > 1) return pendingPeer(signal)
        await completeSuccessfulSignaling(route, signal, observer)
        observer?.dataChannelOpened(CANDIDATE_COUNTS)
        return {
          ...fakePeer(), close,
          subscribePathRoute: (listener) => {
            listeners.add(listener)
            return () => { listeners.delete(listener) }
          },
        }
      },
    }, undefined, { policy: 'p2p-only' })
    const activation = connectivity.begin('download')
    await waitForMicrotaskCondition('direct lane publication', () => lanes.eligibleSize(activation.routes) === 1)
    await turn()
    for (const listener of listeners) listener(undefined)
    expect(lanes.eligibleSize(activation.routes)).toBe(0)
    expect(listeners.size).toBe(0)
    await waitForMicrotaskCondition('same-owner route replacement', () => calls === 2)
    expect(close).toHaveBeenCalledOnce()
    activation.close()
    await connectivity.close()
  })

  it('ends p2p-only waiting when the direct path reaches a terminal outcome', async () => {
    const { connectivity, lanes } = fixture({
      offer: async () => { throw new CandidateLimitExceededError(64) },
    }, undefined, { policy: 'p2p-only' })
    const activation = connectivity.begin('download')
    const fetched = lanes.fetch(relayDemand(), activation.routes, new AbortController().signal)
    await expect(fetched).rejects.toThrow('No authenticated direct path is available')
    await connectivity.close()
  })

  it('keeps relay-only browse and content entirely outside the ICE owner', async () => {
    const offers = new SuccessfulOffers()
    const clock = new ManualRecoveryClock()
    const { connectivity, session, lanes } = fixture(offers, undefined, { policy: 'relay-only', peerRecovery: { clock } })
    const demand = lanes.schedulingDemand()
    vi.spyOn(lanes, 'schedulingDemand').mockReturnValue({ ...demand, remainingBytes: 8 << 20, networkWaitingBytes: 1 })
    connectivity.beginBrowse()
    const activation = connectivity.begin('download')
    for (let i = 0; i < 6; i++) await clock.advance(1000)
    expect(offers.calls).toBe(0)
    expect(session.sendTURNControl).not.toHaveBeenCalled()
    expect(activation.routes.allows('turn')).toBe(false)
    expect(activation.routes.allows('application-relay')).toBe(true)
    expect(activation.routes.allows('direct')).toBe(false)
    activation.close()
    await connectivity.close()
  })

  it('keeps initial and additional relays ineligible for p2p-only content', async () => {
    const admitted: ContentLaneAdmissionObservation[] = []
    const { connectivity, lanes, session } = fixture(new PendingOffers(), lane => admitted.push(lane), { policy: 'p2p-only' })
    const activation = connectivity.begin('download')
    const grant = await session.requestLaneGrant(0)
    await session.adoptGrantedLane(fakePeer(), grant)
    connectivity.addRelayLane(grant.laneId)
    expect([lanes.laneIds(), admitted, lanes.eligibleSize(activation.routes)]).toEqual([[], [], 0])
    await expect(lanes.requests.run({ kind: 'list_children' }, async ({ laneId }) => laneId)).resolves.toBe(grant.laneId)
    expect([activation.routes.allows('direct'), activation.routes.allows('turn')]).toEqual([true, false])
    activation.close()
    await connectivity.close()
  })
})

class FakeSession {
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
    await awaitOptionalGate(this.attachGate, options.signal)
    options.signal?.throwIfAborted()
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

class PendingOffers implements OfferChannelFactory {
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

class SuccessfulOffers implements OfferChannelFactory {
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

class GatedDetachedPeerCleanupOffers implements OfferChannelFactory {
  calls = 0
  peerCloseCalls = 0
  routeCloseCalls = 0
  readonly #peerCloseGate = deferred<void>()
  readonly #routeCloseGate = deferred<void>()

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
    const closeRoute = route.close.bind(route)
    route.close = async (cause?: unknown) => {
      this.routeCloseCalls += 1
      await this.#routeCloseGate.promise
      await closeRoute(cause)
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

  releaseRouteClose(): void {
    this.#routeCloseGate.resolve()
  }
}

const CANDIDATE_COUNTS: CandidateCounts = Object.freeze({
  localEmitted: 1,
  remoteAccepted: 1,
})

async function completeSuccessfulSignaling(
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

class DeferredSuccessfulOffers implements OfferChannelFactory {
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

function authenticatedPeerFailure(code: number): AuthenticatedPeerOperationError {
  return new AuthenticatedPeerOperationError(createReceivedProtocolError({
    requestKind: 'peer_offer', correlation: Object.freeze({
      protocolSessionId: createProtocolSessionIdentity(identity(90)),
      protocolOperationId: createProtocolOperationIdentity(80n),
    }), content: {
      scope: 'peer', code: code, retryable: false
    }
  }))
}

function fakePeer(): PeerChannel {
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

function pendingPeer(signal: AbortSignal): Promise<PeerChannel> {
  return new Promise((_resolve, reject) => {
    const abort = () => reject(signal.reason)
    signal.addEventListener('abort', abort, { once: true })
    if (signal.aborted) abort()
  })
}

function deferred<T>(): {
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

function fixture(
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

function mockNetworkDemand(lanes: LaneSet, clock: ManualRecoveryClock, remainingKnown = true) {
  return vi.spyOn(lanes, 'schedulingDemand').mockImplementation(() => ({
    queuedBytes: 100, queuedBlocks: 10, networkWaitingBytes: 100, capacityWaitingBytes: 0,
    inFlightBytes: 100, unfinishedBytes: 100, usefulBytes: clock.now(), outputBytes: clock.now(),
    remainingBytes: 1_000_000, remainingKnown,
  }))
}

async function turn(): Promise<void> {
  for (let index = 0; index < 20; index += 1) await Promise.resolve()
}

async function waitForMicrotaskCondition(
  description: string,
  condition: () => boolean,
): Promise<void> {
  for (let index = 0; index < 100; index += 1) {
    if (condition()) return
    await Promise.resolve()
  }
  throw new Error(`Timed out waiting for ${description}`)
}

class ManualRecoveryClock implements PeerRecoveryClock {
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

function relayDemand(): BlockDemand {
  return {
    descriptor: RELAY_DESCRIPTOR,
    leaseId: identity(54),
    localBlockIndex: 0n,
  }
}

afterEach(() => vi.useRealTimers())

describe('v2 receiver content activation policy', () => {
  it('does no content-route or peer work while the receiver only browses', async () => {
    vi.useFakeTimers()
    const offers = new PendingOffers()
    const { connectivity, lanes } = fixture(offers)
    expect(offers.calls).toBe(0)
    expect(vi.getTimerCount()).toBe(0)
    expect(lanes.size).toBe(0)
    await connectivity.close()
  })

  it('keeps relay usable without allocating a binding when the native API is absent', async () => {
    vi.useFakeTimers()
    const offers = new SuccessfulOffers()
    const diagnostics: PeerAttemptTraceEvent[] = []
    let randomCalls = 0
    const { connectivity, lanes } = fixture(offers, undefined, {
      nativePeerUsable: () => false,
      randomBytes: (length) => {
        randomCalls += 1
        return new Uint8Array(length).fill(8)
      },
      attemptTraceObserver: (event) => diagnostics.push(event),
    })

    const preview = connectivity.begin('preview')
    await turn()

    expect(offers.calls).toBe(0)
    expect(randomCalls).toBe(0)
    expect(diagnostics).toEqual([])
    expect(lanes.laneIds()).toEqual([1])
    expect(preview.routes.allows('application-relay')).toBe(true)

    preview.close()
    await connectivity.close()
  })

  it('contains API-gate exceptions without starting a task rejection', async () => {
    vi.useFakeTimers()
    const offers = new SuccessfulOffers()
    const predicateFailure = new Error('synthetic API gate failure')
    const { connectivity, lanes } = fixture(offers, undefined, {
      nativePeerUsable: () => { throw predicateFailure },
    })

    const preview = connectivity.begin('preview')
    await turn()

    expect(offers.calls).toBe(0)
    expect(lanes.laneIds()).toEqual([1])
    expect(preview.routes.allows('application-relay')).toBe(true)

    preview.close()
    await expect(connectivity.close()).resolves.toBeUndefined()
  })

  it('emits one schema-valid lifecycle and does not fail it during normal cleanup', async () => {
    vi.useFakeTimers()
    const diagnostics: PeerAttemptTraceEvent[] = []
    const { connectivity, lanes } = fixture(new SuccessfulOffers(), undefined, {
      attemptTraceObserver: (event) => diagnostics.push(event),
    })

    const preview = connectivity.begin('preview')
    await turn()

    expect(lanes.laneIds()).toEqual([1, 2])
    expect(diagnostics.filter((event) => event.stage !== 'provider-fact').map((event) => event.stage)).toEqual([
      'started',
      'negotiation-deadline-armed',
      'offer-created',
      'offer-sent',
      'answer-received',
      'datachannel-open',
      'admission-deadline-armed',
      'grant-requested',
      'grant-received',
      'lane-hello-sent',
      'admission-response-received',
      'admission-response-settled',
      'lane-attached',
      'admitted',
    ])
    expect(diagnostics.every((event) =>
      event.correlation.protocolSessionId?.kind === 'protocol_session' &&
      event.correlation.peerPathId?.kind === 'peer_path' &&
      event.correlation.peerAttemptId?.kind === 'peer_attempt'
    )).toBe(true)
    expect(diagnostics.at(-1)).toMatchObject({
      stage: 'admitted',
      correlation: { lane: { id: 2, epoch: 1 } },
    })

    preview.close()
    await connectivity.close()
    expect(diagnostics.filter((event) => event.stage === 'failed')).toEqual([])
  })

  it('isolates observer exceptions from authenticated lane admission', async () => {
    vi.useFakeTimers()
    const stages: string[] = []
    const { connectivity, lanes, errors } = fixture(new SuccessfulOffers(), undefined, {
      attemptTraceObserver: (event) => {
        stages.push(event.stage)
        throw new Error('synthetic diagnostic observer failure')
      },
    })

    const preview = connectivity.begin('preview')
    await turn()

    expect(stages.at(-1)).toBe('admitted')
    expect(lanes.laneIds()).toEqual([1, 2])
    expect(errors).toEqual([])

    preview.close()
    await connectivity.close()
  })

  it('blocks grant, attach, and admission after a post-Open authenticated failure', async () => {
    vi.useFakeTimers()
    const diagnostics: PeerAttemptTraceEvent[] = []
    const { connectivity, lanes, session } = fixture(new SuccessfulOffers(), undefined, {
      attemptTraceObserver: (event) => diagnostics.push(event),
    })
    session.grantGate = new Promise<void>(() => undefined)
    const preview = connectivity.begin('preview')
    await turn()
    expect(session.grantCalls).toBe(1)

    session.failPeerOperation(authenticatedPeerFailure(0x5004))
    await turn()

    expect(diagnostics.filter((event) => event.stage !== 'provider-fact').map((event) => event.stage)).toEqual([
      'started',
      'negotiation-deadline-armed',
      'offer-created',
      'offer-sent',
      'answer-received',
      'datachannel-open',
      'admission-deadline-armed',
      'failed',
    ])
    expect(diagnostics.at(-1)).toMatchObject({
      failedAtStage: 'grant-requested',
      typedErrorCode: 'peer-admission',
      failure: {
        kind: 'authenticated-peer-operation',
        code: 0x5004,
      },
    })
    expect(session.attachCalls).toBe(0)
    expect(lanes.laneIds()).toEqual([1])

    preview.close()
    await connectivity.close()
    expect(diagnostics.filter((event) => event.stage === 'failed')).toHaveLength(1)
  })

  it('starts and terminalizes an API-present attempt even when negotiation fails', async () => {
    vi.useFakeTimers()
    const diagnostics: PeerAttemptTraceEvent[] = []
    const { connectivity, lanes } = fixture({
      offer: async () => { throw new Error('independent probe did not control this attempt') },
    }, undefined, {
      attemptTraceObserver: (event) => diagnostics.push(event),
    })

    const preview = connectivity.begin('preview')
    await turn()

    expect(diagnostics.filter((event) => event.stage !== 'provider-fact').map((event) => event.stage)).toEqual([
      'started',
      'negotiation-deadline-armed',
      'failed',
    ])
    expect(diagnostics.at(-1)).toMatchObject({
      failedAtStage: 'offer-created',
      failureScope: 'path-terminal',
      typedErrorCode: 'signaling-contract',
    })
    expect(lanes.laneIds()).toEqual([1])
    expect(preview.routes.allows('application-relay')).toBe(true)

    preview.close()
    await connectivity.close()
    expect(diagnostics.filter((event) => event.stage === 'failed')).toHaveLength(1)
  })

  it('cancels a pending attempt without manufacturing failure authority', async () => {
    vi.useFakeTimers()
    const diagnostics: PeerAttemptTraceEvent[] = []
    const offers = new PendingOffers()
    const { connectivity } = fixture(offers, undefined, {
      attemptTraceObserver: (event) => diagnostics.push(event),
    })
    connectivity.begin('preview')
    await turn()

    await connectivity.close()

    expect(offers.aborts).toBe(1)
    expect(diagnostics.filter((event) => event.stage !== 'provider-fact').map((event) => event.stage)).toEqual([
      'started',
      'negotiation-deadline-armed',
    ])
    expect(diagnostics.filter((event) => event.stage === 'failed')).toEqual([])
  })
})

describe('v2 receiver immediate dual-path policy', () => {
  it('admits relay synchronously before a pending peer offer can settle', async () => {
    vi.useFakeTimers()
    const order: string[] = []
    const offers = new PendingOffers(() => order.push('peer-offer'))
    const { connectivity, lanes } = fixture(
      offers,
      (observation) => order.push(`${observation.route}-admitted`),
    )

    const preview = connectivity.begin('preview')

    expect(order).toEqual(['application-relay-admitted'])
    await turn()
    expect(order).toEqual(['application-relay-admitted', 'peer-offer'])
    expect(offers.calls).toBe(1)
    expect(lanes.laneIds()).toEqual([1])
    expect(preview.routes.allows('application-relay')).toBe(true)
    expect(preview.routes.allows('direct')).toBe(true)

    preview.close()
    expect(preview.routes.active).toBe(false)
    await connectivity.close()
  })

  it('gives downloads the same immediate relay and peer authority without size classification', async () => {
    vi.useFakeTimers()
    const offers = new PendingOffers()
    const { connectivity, lanes } = fixture(offers)

    const download = connectivity.begin('download')

    await turn()
    expect(offers.calls).toBe(1)
    expect(lanes.laneIds()).toEqual([1])
    expect(download.routes.allows('application-relay')).toBe(true)
    expect(download.routes.allows('direct')).toBe(true)

    download.close()
    await connectivity.close()
  })

  it('keeps the admitted relay lane usable throughout peer lane grant and attach', async () => {
    vi.useFakeTimers()
    const offers = new DeferredSuccessfulOffers()
    const { connectivity, lanes, session } = fixture(offers)
    const attach = deferred<void>()
    session.attachGate = attach.promise

    const download = connectivity.begin('download')
    await turn()
    expect(offers.calls).toBe(1)
    expect(lanes.laneIds()).toEqual([1])

    offers.succeed()
    await turn()
    expect(session.attachCalls).toBe(1)
    expect(lanes.laneIds()).toEqual([1])

    attach.resolve()
    await turn()
    expect(lanes.laneIds()).toEqual([1, 2])

    download.close()
    await connectivity.close()
  })

  it('observes committed lane admissions without granting the callback policy authority', async () => {
    vi.useFakeTimers()
    const observations: ContentLaneAdmissionObservation[] = []
    const visibleLaneIds: number[][] = []
    const admittedLanes: { current?: LaneSet } = {}
    const result = fixture(
      new SuccessfulOffers(),
      (observation) => {
        observations.push(observation)
        visibleLaneIds.push([...(admittedLanes.current?.laneIds() ?? [])])
        throw new Error('diagnostic callback failed')
      },
    )
    admittedLanes.current = result.lanes

    const download = result.connectivity.begin('download')
    await turn()

    expect(observations).toEqual([
      { laneId: 1, laneEpoch: 0, route: 'application-relay' },
      { laneId: 2, laneEpoch: 1, route: 'direct' },
    ])
    expect(visibleLaneIds).toEqual([[1], [1, 2]])
    expect(observations.every(Object.isFrozen)).toBe(true)
    expect(result.lanes.laneIds()).toEqual([1, 2])
    expect(result.errors).toEqual([])

    download.close()
    await result.connectivity.close()
  })

  it('keeps overlapping activation authority independent while sharing one peer attempt', async () => {
    vi.useFakeTimers()
    const offers = new PendingOffers()
    const { connectivity, lanes } = fixture(offers)
    const preview = connectivity.begin('preview')
    const download = connectivity.begin('download')

    await turn()
    expect(offers.calls).toBe(1)
    expect(lanes.eligibleSize(preview.routes)).toBe(1)
    expect(lanes.eligibleSize(download.routes)).toBe(1)

    preview.close()
    expect(preview.routes.active).toBe(false)
    expect(() => lanes.eligibleSize(preview.routes)).toThrow('Content activation closed')
    expect(lanes.eligibleSize(download.routes)).toBe(1)
    expect(offers.aborts).toBe(0)

    download.close()
    await turn()
    expect(offers.aborts).toBe(1)
    expect(lanes.laneIds()).toEqual([1])
    await connectivity.close()
  })

  it('starts a replacement P2P attempt when a new click races old-attempt cleanup', async () => {
    vi.useFakeTimers()
    const offers = new PendingOffers()
    const { connectivity, session } = fixture(offers)
    const first = connectivity.begin('preview')
    await turn()
    first.close()
    const replacement = connectivity.begin('preview')
    expect(offers.calls).toBe(1)
    expect(replacement.routes.allows('application-relay')).toBe(true)
    await turn()
    expect(offers.calls).toBe(2)
    const [active, idle, reactivated] = session.pathControls
    expect(active?.holdForMilliseconds).toBeGreaterThan(0)
    expect(idle).toMatchObject({ kind: PEER_PATH_CONTROL_KIND.demand, holdForMilliseconds: 0 })
    expect(reactivated).toMatchObject({
      kind: PEER_PATH_CONTROL_KIND.demand, peerPathId: active?.peerPathId,
      holdForMilliseconds: active?.holdForMilliseconds,
    })
    replacement.close()
    await connectivity.close()
    expect(session.pathControls.at(-1)?.kind).toBe(PEER_PATH_CONTROL_KIND.revoke)
    expect(session.pathControls.filter((control) => control.kind === PEER_PATH_CONTROL_KIND.revoke)).toHaveLength(1)
  })

  it('keeps relay admitted through an explicit P2P failure', async () => {
    vi.useFakeTimers()
    const pending = fixture(new PendingOffers())
    const download = pending.connectivity.begin('download')
    expect(pending.lanes.laneIds()).toEqual([1])
    expect(download.routes.allows('application-relay')).toBe(true)
    download.close()
    await pending.connectivity.close()

    const failures = fixture({
      offer: async () => { throw new Error('P2P unavailable') },
    })
    const preview = failures.connectivity.begin('preview')
    await turn()
    expect(failures.lanes.laneIds()).toEqual([1])
    expect(preview.routes.allows('application-relay')).toBe(true)
    expect(failures.errors).toEqual([])
    preview.close()
    await failures.connectivity.close()
  })

  it('hot-switches to relay and starts a replacement peer when a peer lane detaches', async () => {
    vi.useFakeTimers()
    const offers = new SuccessfulOffers()
    const detached: ContentLaneDetachmentObservation[] = []
    const visibleLaneIds: number[][] = []
    const owner: { lanes?: LaneSet } = {}
    const result = fixture(offers, undefined, {
      onContentLaneDetached: (observation) => {
        detached.push(observation)
        visibleLaneIds.push([...(owner.lanes?.laneIds() ?? [])])
        throw new Error('synthetic detach observer failure')
      },
    })
    const { connectivity, lanes, session } = result
    owner.lanes = lanes
    const preview = connectivity.begin('preview')
    await turn()
    expect(lanes.laneIds()).toEqual([1, 2])
    // Lane publication precedes recovery-state settlement by one async handoff.
    await turn()

    session.detach(2)
    await waitForMicrotaskCondition(
      'detachment replacement offer',
      () => offers.calls === 2,
    )
    await waitForMicrotaskCondition(
      'detachment replacement grant',
      () => session.requestedLaneIds.length === 2,
    )
    await waitForMicrotaskCondition(
      'detached logical lane to be readopted',
      () => lanes.laneIds().includes(2),
    )
    expect(detached).toEqual([{ laneId: 2, laneEpoch: 1, route: 'direct' }])
    expect(visibleLaneIds).toEqual([[1]])
    expect(lanes.laneIds()).toEqual([1, 2])
    expect(preview.routes.allows('application-relay')).toBe(true)
    expect(offers.calls).toBe(2)
    expect(session.requestedLaneIds).toEqual([0, 0])
    preview.close()
    await connectivity.close()
  })

  it('joins detached peer cleanup during shutdown while relay remains usable', async () => {
    vi.useFakeTimers()
    const offers = new GatedDetachedPeerCleanupOffers()
    const { connectivity, lanes, session } = fixture(offers)
    const preview = connectivity.begin('preview')
    await turn()
    expect(lanes.laneIds()).toEqual([1, 2])
    await turn()
    expect(offers.routeCloseCalls).toBe(1)
    expect(offers.peerCloseCalls).toBe(0)

    session.detach(2)
    await waitForMicrotaskCondition(
      'detached peer cleanup and supervisor recovery',
      () => offers.peerCloseCalls === 1 && offers.routeCloseCalls === 1 && offers.calls === 2,
    )
    session.detach(2)
    await turn()
    expect(offers.peerCloseCalls).toBe(1)
    expect(offers.routeCloseCalls).toBe(1)

    expect(lanes.laneIds()).toEqual([1])
    await expect(lanes.fetch(
      relayDemand(),
      preview.routes,
      new AbortController().signal,
    )).resolves.toMatchObject({ data: Uint8Array.of(1) })

    let shutdownSettled = false
    const shutdown = connectivity.close().then(() => {
      shutdownSettled = true
    })
    await turn()
    expect(shutdownSettled).toBe(false)
    expect(offers.peerCloseCalls).toBe(1)
    expect(offers.routeCloseCalls).toBe(1)

    offers.releasePeerClose()
    await turn()
    expect(shutdownSettled).toBe(false)

    offers.releaseRouteClose()
    await shutdown
    expect(shutdownSettled).toBe(true)
    expect(offers.peerCloseCalls).toBe(1)
    expect(offers.routeCloseCalls).toBe(1)
  })

  it('keeps relay and the ProtocolSession usable through wave and session exhaustion', async () => {
    const clock = new ManualRecoveryClock()
    const events: PeerRecoveryTraceEvent[] = []
    let attempts = 0
    const result = fixture({
      offer: async () => {
        attempts += 1
        throw new PeerNegotiationError('synthetic transient transport loss')
      },
    }, undefined, {
      recoveryTraceObserver: (event) => events.push(event),
      peerRecovery: {
        clock,
        random: () => 1,
        policy: {
          negotiationBudgetMilliseconds: 100,
          admissionBudgetMilliseconds: 100,
          waveMaxAttempts: 2,
          waveElapsedBudgetMilliseconds: 10_000,
          sessionMaxAttempts: 3,
          sessionActiveElapsedBudgetMilliseconds: 20_000,
          retryInitialBackoffMilliseconds: 1,
          retryBackoffMultiplier: 1,
          retryBackoffMaximumMilliseconds: 1,
          retryJitterMinimumFactor: 1,
          retryJitterMaximumFactor: 1,
        },
      },
    })

    const first = result.connectivity.begin('preview')
    await turn()
    await waitForMicrotaskCondition('reserved delayed retry', () =>
      events.some((event) => event.stage === 'backoff-scheduled'))
    await clock.advance(9_800)
    await waitForMicrotaskCondition('wave exhaustion', () =>
      events.some((event) => event.stage === 'wave-quiesced'))
    expect(attempts).toBe(2)
    expect(events).toContainEqual(expect.objectContaining({
      stage: 'wave-quiesced',
      reason: 'wave-attempt-budget',
    }))

    const rearm = result.connectivity.begin('download')
    await turn()
    expect(attempts).toBe(3)
    expect(events).toContainEqual(expect.objectContaining({
      stage: 'session-budget-exhausted',
      reason: 'session-attempt-budget',
    }))
    expect(result.session.closeCalls).toBe(0)
    expect(result.lanes.laneIds()).toEqual([1])
    await expect(result.lanes.fetch(
      relayDemand(),
      first.routes,
      new AbortController().signal,
    )).resolves.toMatchObject({ data: Uint8Array.of(1) })

    rearm.close()
    first.close()
    await result.connectivity.close()
  })
})

it('a second p2p-only activation fails immediately after terminal path rejection', async () => {
  const { connectivity, lanes } = fixture({
    offer: async () => { throw new CandidateLimitExceededError(64) },
  }, undefined, { policy: 'p2p-only' })
  const first = connectivity.begin('download')
  await expect(lanes.fetch(relayDemand(), first.routes, new AbortController().signal))
    .rejects.toThrow('No authenticated direct path is available')
  await turn()
  const second = connectivity.begin('download')
  await turn()
  const remainsActive = second.routes.active
  second.close()
  await connectivity.close()
  expect(remainsActive).toBe(false)
})

it('route retirement racing publication must not leave the path admitted without a lane', async () => {
  let calls = 0
  const { connectivity, lanes } = fixture({
    offer: async (route, signal, observer) => {
      calls++
      if (calls > 1) return pendingPeer(signal)
      await completeSuccessfulSignaling(route, signal, observer)
      observer?.dataChannelOpened(CANDIDATE_COUNTS)
      return { ...fakePeer(), subscribePathRoute: (listener) => {
        queueMicrotask(() => listener(undefined))
        return () => undefined
      } }
    },
  }, undefined, { policy: 'p2p-only' })
  const activation = connectivity.begin('download')
  for (let i = 0; i < 20; i++) await turn()
  const observed = { calls, eligible: lanes.eligibleSize(activation.routes) }
  activation.close()
  await connectivity.close()
  expect(observed).toEqual({ calls: 2, eligible: 0 })
})
