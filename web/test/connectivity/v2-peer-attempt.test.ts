import { describe, expect, it, vi } from 'vitest'
import type { PeerChannel } from '../../src/connectivity/peer-channel'
import type { OfferChannelFactory } from '../../src/connectivity/peer-offer'
import type { ConnectivityTraceEvent } from '../../src/connectivity/diagnostics'
import { BrowserPeerAttemptExecutor } from '../../src/connectivity/peer-attempt'
import { PeerTabAdmission } from '../../src/connectivity/peer-set/tab-admission'
import type {
  PeerAttemptContext,
  PeerRecoveryClock,
} from '../../src/connectivity/peer-set/path'
import {
  LaneAdmissionRejectedError,
  LaneAdmissionTransportError,
  LaneInstallationError,
  OperationRetryError,
  SessionRuntimeError,
  type ReceiverSessionRuntime,
} from '../../src/session/runtime'
import {
  OPERATION_CANCEL_REASON,
  type OperationCancelReason,
  PeerSignalingRetired,
} from '../../src/session/runtime-types'
import { classifyPeerAttemptFailure } from '../../src/connectivity/peer-failure'
import {
  createPeerPathIdentityValue,
  createProtocolOperationIdentity,
  createProtocolSessionIdentity,
} from '../../src/session/identities'
import { type LaneRejection, LANE_REJECT } from '../../src/session/lane-codec'

class ManualClock implements PeerRecoveryClock {
  readonly sleeps: Array<{
    readonly milliseconds: number
    readonly resolve: () => void
    readonly reject: (reason: unknown) => void
  }> = []
  #now = 0

  now(): number {
    return this.#now
  }

  sleep(milliseconds: number, signal: AbortSignal): Promise<void> {
    return new Promise((resolve, reject) => {
      const abort = () => reject(signal.reason)
      signal.addEventListener('abort', abort, { once: true })
      this.sleeps.push({
        milliseconds,
        resolve: () => {
          this.#now += milliseconds
          signal.removeEventListener('abort', abort)
          resolve()
        },
        reject,
      })
    })
  }

  expire(index: number): void {
    this.sleeps.filter((sleep) => sleep.milliseconds < 100)[index]?.resolve()
  }
}

class FakeSession {
  readonly keys = Object.freeze({ protocolSessionId: identity(90) })
  readonly protocolSessionIdentity = createProtocolSessionIdentity(identity(90))
  readonly grant = Object.freeze({
    laneId: 2,
    laneEpoch: 1,
    grantOperationId: 44n,
    attachNonce: identity(45),
  })
  readonly ids = new Set([1])
  isClosed = false
  cancelCalls = 0
  cancelReasons: OperationCancelReason[] = []
  cancelCauses: unknown[] = []
  cancelGate: Promise<void> | undefined
  cancelFailure: unknown
  onCancelOperation: (() => void) | undefined
  grantGate: Promise<void> | undefined
  grantFailure: unknown
  adoptGate: Promise<void> | undefined
  installationGate: Promise<void> | undefined
  adoptFailure: unknown
  authenticatedRejection: LaneRejection | undefined
  offerNextFailure: unknown
  adoptionClosesPeer = false
  adoptionIgnoresSignal = false

  async beginOperation(kind: number) {
    return {
      id: 43n,
      requestKind: kind,
      next: () => this.offerNextFailure === undefined
        ? new Promise<never>(() => undefined)
        : Promise.reject(this.offerNextFailure),
      cancel: () => undefined,
    }
  }

  async cancelOperation(
    _operation?: unknown,
    cancellation?: { readonly protocolReason: OperationCancelReason; readonly cause?: unknown },
  ): Promise<void> {
    this.cancelCalls += 1
    if (cancellation !== undefined) {
      this.cancelReasons.push(cancellation.protocolReason)
      this.cancelCauses.push(cancellation.cause)
    }
    this.onCancelOperation?.()
    await this.cancelGate
    if (this.cancelFailure !== undefined) throw this.cancelFailure
  }

  async sendOperationMessage(): Promise<void> {}

  availableLaneIds(): readonly number[] {
    return [...this.ids]
  }

  async requestLaneGrant(
    _requestedLaneId: number,
    options: { readonly signal?: AbortSignal },
  ) {
    await optionalGate(this.grantGate, options.signal)
    if (this.grantFailure !== undefined) throw this.grantFailure
    return this.grant
  }

  async adoptGrantedLane(
    peer: PeerChannel,
    grant: typeof this.grant,
    options: { readonly signal?: AbortSignal },
  ) {
    const correlation = {
      grantOperationId: createProtocolOperationIdentity(grant.grantOperationId),
      laneId: grant.laneId,
      laneEpoch: grant.laneEpoch,
    }
    try {
      if (this.adoptionIgnoresSignal) {
        await this.adoptGate
      } else {
        await optionalGate(this.adoptGate, options.signal)
      }
    } catch (error) {
      if (this.adoptionClosesPeer) await peer.close()
      throw error
    }
    if (this.authenticatedRejection !== undefined) {
      const error = new LaneAdmissionRejectedError(this.authenticatedRejection)
      if (this.adoptionClosesPeer) await peer.close()
      return Object.freeze({
        ...correlation,
        disposition: 'rejected' as const,
        installation: 'not-attempted' as const,
        rejection: this.authenticatedRejection,
        error,
      })
    }
    if (this.adoptFailure !== undefined && !(this.adoptFailure instanceof LaneInstallationError)) {
      if (this.adoptionClosesPeer) await peer.close()
      throw this.adoptFailure
    }
    try {
      if (this.adoptionIgnoresSignal) {
        await this.installationGate
      } else {
        await optionalGate(this.installationGate, options.signal)
      }
    } catch (cause) {
      const error = new LaneInstallationError({ cause })
      if (this.adoptionClosesPeer) await peer.close()
      return Object.freeze({
        ...correlation,
        disposition: 'accepted' as const,
        installation: 'failed' as const,
        error,
      })
    }
    if (this.adoptFailure instanceof LaneInstallationError) {
      if (this.adoptionClosesPeer) await peer.close()
      return Object.freeze({
        ...correlation,
        disposition: 'accepted' as const,
        installation: 'failed' as const,
        error: this.adoptFailure,
      })
    }
    this.ids.add(grant.laneId)
    return Object.freeze({
      ...correlation,
      disposition: 'accepted' as const,
      installation: 'installed' as const,
    })
  }

  async retireLane(laneId: number, laneEpoch: number): Promise<void> {
    if (laneEpoch === this.grant.laneEpoch) this.ids.delete(laneId)
  }

  async close(): Promise<void> {
    this.isClosed = true
  }
}

class ControlledOffers implements OfferChannelFactory {
  readonly opened = deferred<PeerChannel>()
  signal: AbortSignal | undefined

  async offer(
    route: Parameters<OfferChannelFactory['offer']>[0],
    signal: AbortSignal,
    observer?: Parameters<OfferChannelFactory['offer']>[2],
  ): Promise<PeerChannel> {
    this.signal = signal
    signal.addEventListener('abort', () => this.opened.reject(signal.reason), { once: true })
    const counts = Object.freeze({ localEmitted: 0, remoteAccepted: 0 })
    observer?.offerCreated(counts)
    await route.send({ kind: 'offer', payload: { type: 'offer', sdp: 'v=0\r\n' } }, signal)
    observer?.offerSent(counts)
    const peer = await this.opened.promise
    observer?.answerReceived(counts)
    observer?.dataChannelOpened(counts, async () => null)
    return peer
  }
}

class CountingPeer implements PeerChannel {
  readonly availability = new AbortController()
  readonly unavailable = this.availability.signal
  readonly state = 'open'
  readonly frames = new ReadableStream<Uint8Array>()
  readonly opened = Promise.resolve()
  readonly done = Promise.resolve()
  readonly reason = undefined
  closes = 0

  async send(): Promise<void> {}
  async sendTerminal(): Promise<void> {}
  async close(): Promise<void> {
    this.availability.abort(new Error('Peer closed'))
    this.closes += 1
  }
}

function fixture(
  tabAdmission?: PeerTabAdmission,
  trackSignalingCleanup?: (task: Promise<void>) => void,
) {
  const session = new FakeSession()
  const offers = new ControlledOffers()
  const clock = new ManualClock()
  const diagnostics: ConnectivityTraceEvent[] = []
  const publications: unknown[] = []
  const publish = vi.fn((candidate: unknown) => { publications.push(candidate); return true })
  let randomSeed = 10
  const executor = new BrowserPeerAttemptExecutor({
    tabAdmission: tabAdmission ?? new PeerTabAdmission({}, clock),
    session: session as unknown as ReceiverSessionRuntime,
    offers,
    peerPathIdentity: identity(7),
    clock,
    randomBytes: (length) => new Uint8Array(length).fill(randomSeed++),
    publish,
    ...(trackSignalingCleanup === undefined ? {} : { trackSignalingCleanup }),
    trace: { current: (event) => diagnostics.push(event) },
  })
  return { clock, diagnostics, executor, offers, publications, publish, session }
}

function attemptContext(phases: string[] = []): PeerAttemptContext {
  return Object.freeze({
    protocolSessionId: createProtocolSessionIdentity(identity(90)),
    peerPathId: createPeerPathIdentityValue(identity(7)),
    waveOrdinal: 1,
    waveAttemptOrdinal: 1,
    sessionAttemptOrdinal: 1, purpose: 'initial' as const,
    peerSlot: 0, attemptSequence: 1n,
    negotiationBudgetMilliseconds: 10,
    admissionBudgetMilliseconds: 20,
    phaseChanged: (phase: string) => phases.push(phase),
  }) as PeerAttemptContext
}

describe('browser peer attempt phase executor', () => {
  it('retires an installed lane through its session before cleaning up rejected publication', async () => {
    const { executor, offers, publish, session } = fixture()
    const peer = new CountingPeer()
    publish.mockReturnValue(false)
    const retire = vi.spyOn(session, 'retireLane')
    const close = vi.spyOn(peer, 'close')
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await expect(attempt.result).resolves.toMatchObject({ type: 'failed' })
    expect(retire).toHaveBeenCalledExactlyOnceWith(session.grant.laneId, session.grant.laneEpoch)
    expect(retire.mock.invocationCallOrder[0]).toBeLessThan(close.mock.invocationCallOrder[0]!)
    expect(session.availableLaneIds()).toEqual([1])
    expect(peer.closes).toBe(1)
  })

  it('keeps queued receivers outside the provider and releases capacity after exact-owner cancellation', async () => {
    const admission = new PeerTabAdmission({ concurrentAttempts: 1 })
    const first = fixture(admission)
    const cancelled = fixture(admission)
    const survivor = fixture(admission)
    const context = { ...attemptContext(), admissionWaitBudgetMilliseconds: 1_000 }
    const active = first.executor.createAttempt(context)
    await turns()
    const queued = cancelled.executor.createAttempt(context)
    const next = survivor.executor.createAttempt(context)
    await turns()
    expect(first.offers.signal).toBeDefined()
    expect(cancelled.offers.signal).toBeUndefined()
    expect(survivor.offers.signal).toBeUndefined()
    expect(cancelled.clock.sleeps).toEqual([])
    queued.cancel('last-activation')
    await expect(queued.result).resolves.toEqual({ type: 'lifecycle-cancelled', owner: 'last-activation' })
    expect(first.offers.signal?.aborted).toBe(false)
    active.cancel('last-activation')
    await active.result
    await turns()
    expect(survivor.offers.signal).toBeDefined()
    next.cancel('last-activation')
    await next.result
  })

  it('starts a fresh admission deadline only after local DataChannel Open', async () => {
    const phases: string[] = []
    const { clock, diagnostics, executor, offers, publications } = fixture()
    const peer = new CountingPeer()
    const attempt = executor.createAttempt(attemptContext(phases))
    await turns()

    expect(clock.sleeps.filter((sleep) => sleep.milliseconds < 100).map((sleep) => sleep.milliseconds)).toEqual([10])
    offers.opened.resolve(peer)
    await turns()
    expect(phases).toEqual(['admission'])
    expect(clock.sleeps.filter((sleep) => sleep.milliseconds < 100).map((sleep) => sleep.milliseconds)).toEqual([10, 20])

    await expect(attempt.result).resolves.toEqual({
      type: 'admitted',
      lane: { laneId: 2, laneEpoch: 1 },
    })
    expect(publications).toHaveLength(1)
    expect(peer.closes).toBe(0)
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
      event.correlation.peerPathId?.kind === 'peer_path'
    )).toBe(true)
    const forbiddenAuthorityFields = [
      'sdp',
      'candidate',
      'candidateAddress',
      'candidatePort',
      'selectedPair',
      'attachNonce',
      'proof',
      'capability',
    ]
    expect(diagnostics.some((event) =>
      forbiddenAuthorityFields.some((field) => Object.hasOwn(event, field))
    )).toBe(false)
    expect(JSON.stringify(diagnostics)).not.toContain('v=0')
  })

  it('returns a typed negotiation timeout and never starts admission', async () => {
    const { clock, executor } = fixture()
    const attempt = executor.createAttempt(attemptContext())
    await turns()
    clock.expire(0)

    await expect(attempt.result).resolves.toMatchObject({
      type: 'failed',
      failure: {
        kind: 'local-transient',
        phase: 'negotiation',
        reason: 'negotiation-timeout',
      },
    })
  })

  it('uses the admission budget while a grant is delayed and closes its peer once', async () => {
    const { clock, executor, offers, session } = fixture()
    const peer = new CountingPeer()
    session.grantGate = new Promise(() => undefined)
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()
    clock.expire(1)

    await expect(attempt.result).resolves.toMatchObject({
      type: 'failed',
      failure: {
        kind: 'local-transient',
        phase: 'admission',
        reason: 'admission-timeout',
      },
    })
    expect(peer.closes).toBe(1)
  })

  it('retains an authenticated rejection when timeout and settlement race', async () => {
    const { clock, executor, offers, session } = fixture()
    const peer = new CountingPeer()
    const rejection = Object.freeze({
      code: LANE_REJECT.admissionLimited,
      retryAfterMilliseconds: 1_000,
    })
    session.authenticatedRejection = rejection
    session.adoptionClosesPeer = true
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()
    clock.expire(1)

    await expect(attempt.result).resolves.toEqual({
      type: 'failed',
      failure: { kind: 'authenticated-lane-rejection', rejection },
    })
    expect(peer.closes).toBe(1)
  })

  it('retains a late authenticated installation failure after admission timeout', async () => {
    const { clock, diagnostics, executor, offers, publications, session } = fixture()
    const peer = new CountingPeer()
    const installation = deferred<void>()
    const installationError = new LaneInstallationError({ cause: new Error('install failed') })
    session.installationGate = installation.promise
    session.adoptionIgnoresSignal = true
    session.adoptFailure = installationError
    session.adoptionClosesPeer = true
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()

    clock.expire(1)
    await turns()
    expect(diagnostics).toContainEqual(expect.objectContaining({
      eventName: 'peer_attempt',
      stage: 'admission-deadline-expired',
      phase: 'admission',
    }))
    installation.resolve()

    await expect(attempt.result).resolves.toEqual({
      type: 'failed',
      failure: {
        kind: 'local-transient',
        phase: 'admission',
        reason: 'lane-installation-failed',
      },
    })
    expect(publications).toHaveLength(0)
    expect(peer.closes).toBe(1)
  })

  it('retains a late authenticated installation failure after lifecycle cancellation', async () => {
    const { executor, offers, publications, session } = fixture()
    const peer = new CountingPeer()
    const installation = deferred<void>()
    const installationError = new LaneInstallationError({ cause: new Error('install failed') })
    session.installationGate = installation.promise
    session.adoptionIgnoresSignal = true
    session.adoptFailure = installationError
    session.adoptionClosesPeer = true
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()

    attempt.cancel('last-activation')
    await turns()
    installation.resolve()

    await expect(attempt.result).resolves.toEqual({
      type: 'failed',
      failure: {
        kind: 'local-transient',
        phase: 'admission',
        reason: 'lane-installation-failed',
      },
    })
    expect(publications).toHaveLength(0)
    expect(peer.closes).toBe(1)
  })

  it('does not double-close a candidate consumed by failed runtime adoption', async () => {
    const { executor, offers, session } = fixture()
    const peer = new CountingPeer()
    session.adoptionClosesPeer = true
    session.adoptFailure = new LaneAdmissionTransportError('synthetic transport loss')
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)

    await expect(attempt.result).resolves.toMatchObject({
      type: 'failed',
      failure: { kind: 'local-transient', phase: 'admission', reason: 'transport-loss' },
    })
    expect(peer.closes).toBe(1)
  })

  it('retains a verified late success after its deadline has requested cancellation', async () => {
    const { clock, diagnostics, executor, offers, publications, session } = fixture()
    const peer = new CountingPeer()
    const settlement = deferred<void>()
    session.adoptGate = settlement.promise
    session.adoptionIgnoresSignal = true
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()

    clock.expire(1)
    await turns()
    settlement.resolve()

    await expect(attempt.result).resolves.toMatchObject({ type: 'admitted' })
    expect(publications).toHaveLength(1)
    expect(diagnostics).toContainEqual(expect.objectContaining({
      eventName: 'peer_attempt',
      stage: 'admission-deadline-expired',
      phase: 'admission',
    }))
    expect(peer.closes).toBe(0)
  })

  it('allocates a fresh AttemptID for every synchronously returned handle', async () => {
    const { executor } = fixture()
    const first = executor.createAttempt(attemptContext())
    const second = executor.createAttempt(attemptContext())
    expect(first.attemptId.copyBytes()).not.toEqual(second.attemptId.copyBytes())
    first.cancel('runtime-stop')
    second.cancel('runtime-stop')
    await Promise.all([first.result, second.result])
  })

  it('classifies OperationRetryError on a delayed PeerOffer as retryable without stopping the path or session', async () => {
    const { diagnostics, executor, session } = fixture()
    session.offerNextFailure = new OperationRetryError()
    const attempt = executor.createAttempt(attemptContext())

    const result = await attempt.result
    expect(result).toEqual({
      type: 'failed',
      failure: {
        kind: 'local-transient',
        phase: 'negotiation',
        reason: 'operation-retry',
      },
    })
    if (result.type !== 'failed') throw new Error('expected failed attempt result')
    expect(classifyPeerAttemptFailure(result.failure)).toEqual({
      type: 'retry-attempt',
      reason: 'local-transient',
    })
    expect(session.isClosed).toBe(false)
    expect(diagnostics).toContainEqual(expect.objectContaining({
      eventName: 'peer_attempt',
      stage: 'failed',
      failure: { kind: 'local-transient', phase: 'negotiation', reason: 'operation-retry' },
      failureScope: 'attempt-transient',
      typedErrorCode: 'peer-negotiation',
      retryable: true,
    }))
  })

  it('keeps unknown local signaling errors fail-closed at path scope', async () => {
    const { executor, session } = fixture()
    session.offerNextFailure = new Error('unexpected local signaling bug')
    const attempt = executor.createAttempt(attemptContext())

    const result = await attempt.result
    expect(result).toEqual({
      type: 'failed',
      failure: { kind: 'local-contract', code: 'unknown-local-failure' },
    })
    if (result.type !== 'failed') throw new Error('expected failed attempt result')
    expect(classifyPeerAttemptFailure(result.failure)).toEqual({
      type: 'stop-path',
      reason: 'local-contract',
    })
    expect(session.isClosed).toBe(false)
  })

  it('classifies lane-scoped requestLaneGrant failures as retryable admission transport loss', async () => {
    const { executor, offers, session } = fixture()
    const peer = new CountingPeer()
    session.grantFailure = new SessionRuntimeError('lane', 'Session writer queue is full')
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)

    const result = await attempt.result
    expect(result).toEqual({
      type: 'failed',
      failure: { kind: 'local-transient', phase: 'admission', reason: 'transport-loss' },
    })
    if (result.type !== 'failed') throw new Error('expected failed attempt result')
    expect(classifyPeerAttemptFailure(result.failure)).toEqual({
      type: 'retry-attempt',
      reason: 'local-transient',
    })
    expect(session.isClosed).toBe(false)
    expect(peer.closes).toBe(1)
  })
})

describe('admitted peer signaling retirement', () => {
  it('records admitted before retiring signaling non-blockingly and tracks shutdown cleanup', async () => {
    const cleanupTasks: Promise<void>[] = []
    const { diagnostics, executor, offers, publications, session } = fixture(
      undefined,
      (task) => cleanupTasks.push(task),
    )
    const cancelGate = deferred<void>()
    let admittedRecordedBeforeCancel = false
    session.cancelGate = cancelGate.promise
    session.onCancelOperation = () => {
      admittedRecordedBeforeCancel = diagnostics.some(
        (event) => event.eventName === 'peer_attempt' && event.stage === 'admitted',
      )
    }

    const peer = new CountingPeer()
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)

    await expect(attempt.result).resolves.toEqual({
      type: 'admitted',
      lane: { laneId: 2, laneEpoch: 1 },
    })
    expect(admittedRecordedBeforeCancel).toBe(true)
    expect(session.cancelCalls).toBe(1)
    expect(session.cancelReasons).toEqual([OPERATION_CANCEL_REASON.admitted])
    expect(session.cancelCauses).toHaveLength(1)
    expect(session.cancelCauses[0]).toBeInstanceOf(PeerSignalingRetired)
    expect(publications).toHaveLength(1)
    expect(Object.hasOwn(publications[0] as object, 'route')).toBe(false)
    expect(cleanupTasks).toHaveLength(1)

    let cleanupSettled = false
    const joined = cleanupTasks[0]!.then(() => { cleanupSettled = true })
    await turns()
    expect(cleanupSettled).toBe(false)

    cancelGate.resolve()
    await joined
    expect(cleanupSettled).toBe(true)
  })

  it('keeps admission successful if signaling retirement or cleanup tracking fails', async () => {
    const { executor, offers, session } = fixture(undefined, () => {
      throw new Error('synthetic cleanup tracker failure')
    })
    session.cancelFailure = new Error('synthetic cancel failure')
    const peer = new CountingPeer()
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)

    await expect(attempt.result).resolves.toEqual({
      type: 'admitted',
      lane: { laneId: 2, laneEpoch: 1 },
    })
    expect(session.cancelCalls).toBe(1)
    expect(session.cancelReasons).toEqual([OPERATION_CANCEL_REASON.admitted])
    expect(peer.closes).toBe(0)
  })

  it.each(['last-activation', 'runtime-stop', 'generation-replaced'] as const)(
    'rolls back a late installed lane without publishing or emitting CancelReasonAdmitted after %s cancel',
    async (owner) => {
      const cleanupTasks: Promise<void>[] = []
      const { diagnostics, executor, offers, publish, session } = fixture(
        undefined,
        (task) => cleanupTasks.push(task),
      )
      const installation = deferred<void>()
      session.installationGate = installation.promise
      session.adoptionIgnoresSignal = true
      const retire = vi.spyOn(session, 'retireLane')
      const peer = new CountingPeer()
      const close = vi.spyOn(peer, 'close')
      const attempt = executor.createAttempt(attemptContext())
      offers.opened.resolve(peer)
      await turns()

      attempt.cancel(owner)
      await turns()
      installation.resolve()

      await expect(attempt.result).resolves.toEqual({ type: 'lifecycle-cancelled', owner })
      expect(publish).not.toHaveBeenCalled()
      expect(cleanupTasks).toHaveLength(0)
      expect(session.cancelReasons).toEqual([OPERATION_CANCEL_REASON.superseded])
      expect(diagnostics.some((event) => event.stage === 'admitted' || event.stage === 'failed')).toBe(false)
      expect(retire).toHaveBeenCalledExactlyOnceWith(session.grant.laneId, session.grant.laneEpoch)
      expect(retire.mock.invocationCallOrder[0]).toBeLessThan(close.mock.invocationCallOrder[0]!)
      expect(session.availableLaneIds()).toEqual([1])
      expect(peer.closes).toBe(1)
    },
  )

  it('retains a verified late installation after recovery-budget cancellation', async () => {
    const { diagnostics, executor, offers, publications, session } = fixture()
    const installation = deferred<void>()
    session.installationGate = installation.promise
    session.adoptionIgnoresSignal = true
    const peer = new CountingPeer()
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()

    attempt.cancel('recovery-budget')
    await turns()
    installation.resolve()

    await expect(attempt.result).resolves.toEqual({
      type: 'admitted',
      lane: { laneId: 2, laneEpoch: 1 },
    })
    expect(publications).toHaveLength(1)
    expect(session.cancelReasons).toEqual([OPERATION_CANCEL_REASON.admitted])
    expect(diagnostics.some((event) => event.stage === 'admitted')).toBe(true)
    expect(peer.closes).toBe(0)
  })

  it('escalates a recovery-budget cancel when an explicit lifecycle cancel arrives before publication', async () => {
    const { diagnostics, executor, offers, publish, session } = fixture()
    const installation = deferred<void>()
    session.installationGate = installation.promise
    session.adoptionIgnoresSignal = true
    const peer = new CountingPeer()
    const attempt = executor.createAttempt(attemptContext())
    offers.opened.resolve(peer)
    await turns()

    attempt.cancel('recovery-budget')
    attempt.cancel('last-activation')
    await turns()
    installation.resolve()

    await expect(attempt.result).resolves.toEqual({
      type: 'lifecycle-cancelled',
      owner: 'last-activation',
    })
    expect(publish).not.toHaveBeenCalled()
    expect(session.cancelReasons).toEqual([OPERATION_CANCEL_REASON.superseded])
    expect(diagnostics.some((event) => event.stage === 'admitted' || event.stage === 'failed')).toBe(false)
    expect(session.availableLaneIds()).toEqual([1])
    expect(peer.closes).toBe(1)
  })
})

async function optionalGate(gate: Promise<void> | undefined, signal?: AbortSignal): Promise<void> {
  signal?.throwIfAborted()
  if (gate === undefined) return
  await Promise.race([
    gate,
    new Promise<void>((_resolve, reject) => {
      const abort = () => reject(signal?.reason)
      signal?.addEventListener('abort', abort, { once: true })
    }),
  ])
}

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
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

async function turns(): Promise<void> {
  for (let index = 0; index < 30; index += 1) await Promise.resolve()
}
