import { describe, expect, it } from 'vitest'
import type { CandidateCounts } from '../../src/connectivity/diagnostics'
import { BrowserPeerConnections } from '../../src/connectivity/browser-peer/connections'
import type { PeerProviderFact } from '../../src/connectivity/peer-set/provider-facts'

import {
  BrowserOfferChannelFactory,
  browserPeerConnectionAvailable,
  CandidateLimitExceededError,
  MAX_ICE_CANDIDATES_PER_PEER,
  PeerNegotiationError,
  SIGNAL_KIND_ANSWER,
  SIGNAL_KIND_CANDIDATE,
  SIGNAL_KIND_OFFER,
  UnexpectedDataChannelError,
  type ConnectivitySignal,
  type SignalingRoute,
  type PeerOfferAttemptObserver,
} from '../../src/connectivity'
import { TERMINAL_INTENT_CONTROL } from '../../src/transport/webrtc'
import { FakeRTCDataChannel } from '../transport/webrtc/fakes'

type FatalWaitKind = 'SDP' | 'ICE' | 'signaling'
type NegotiationFixture = ReturnType<typeof negotiationFixture>
type OpenedPeerChannel = Awaited<ReturnType<BrowserOfferChannelFactory['offer']>>
type ErrorConstructor = new (...args: never[]) => Error

interface FatalCallbackCase {
  readonly fatalName: string
  readonly maximumCandidates: number
  readonly errorType: ErrorConstructor
  readonly expectedMessage: RegExp
  readonly trigger: (fixture: NegotiationFixture) => FakeRTCDataChannel | undefined
}

type InFlightFatalWait =
  | {
    readonly phase: 'opening'
    readonly fixture: NegotiationFixture
    readonly opening: Promise<OpenedPeerChannel>
  }
  | {
    readonly phase: 'established'
    readonly fixture: NegotiationFixture
    readonly channel: OpenedPeerChannel
    readonly closing: Promise<void>
  }

const FATAL_WAIT_KINDS = ['SDP', 'ICE', 'signaling'] as const satisfies readonly FatalWaitKind[]
const LOCAL_CANDIDATE_REPLAY_STRESS_COUNT = 300

const FATAL_CALLBACK_CASES = [
  {
    fatalName: 'an unexpected remote DataChannel',
    maximumCandidates: MAX_ICE_CANDIDATES_PER_PEER,
    errorType: UnexpectedDataChannelError,
    expectedMessage: /unexpected DataChannel/u,
    trigger: (fixture) => fixture.peer.emitUnexpectedDataChannel(),
  },
  {
    fatalName: 'PeerConnection failure',
    maximumCandidates: MAX_ICE_CANDIDATES_PER_PEER,
    errorType: PeerNegotiationError,
    expectedMessage: /entered failed state/u,
    trigger: (fixture) => {
      fixture.peer.fail()
      return undefined
    },
  },
  {
    fatalName: 'local candidate serialization failure',
    maximumCandidates: MAX_ICE_CANDIDATES_PER_PEER,
    errorType: PeerNegotiationError,
    expectedMessage: /encode a local ICE candidate/u,
    trigger: (fixture) => {
      fixture.peer.emitBrokenCandidate()
      return undefined
    },
  },
] satisfies readonly FatalCallbackCase[]

const FATAL_WAIT_MATRIX = FATAL_WAIT_KINDS.flatMap((waitKind) =>
  FATAL_CALLBACK_CASES.map((fatal) => ({ waitKind, fatal })),
)

describe('browser offer negotiation', () => {
  it('probes the injected runtime instead of inferring peer support from browser identity', () => {
    expect(browserPeerConnectionAvailable({})).toBe(false)
    expect(browserPeerConnectionAvailable({ RTCPeerConnection: undefined })).toBe(false)
    expect(browserPeerConnectionAvailable({ RTCPeerConnection: class {} })).toBe(true)
  })

  it('has no PeerConnection, offer, or ICE side effect before explicit offer', () => {
    let creations = 0
    const factory = new BrowserOfferChannelFactory({
      peerConnections: new BrowserPeerConnections({ createPeerConnection: () => {
        creations += 1
        return new FakeNegotiationPeer().asPeer()
      } }),
    })

    expect(factory).toBeDefined()
    expect(creations).toBe(0)
  })

  it('sends offer then candidates and buffers remote candidates until the answer', async () => {
    const fixture = negotiationFixture()
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    expect(fixture.route.sent[0]).toEqual({
      kind: SIGNAL_KIND_OFFER,
      payload: { type: 'offer', sdp: 'local-offer' },
    })

    fixture.peer.emitCandidate('candidate:5001 1 UDP 2113937151 192.0.2.1 5001 typ host')
    fixture.route.push(candidateSignal('remote-before-answer'))
    await settle()
    expect(fixture.peer.addedCandidates).toHaveLength(0)
    expect(fixture.route.sent[1]).toMatchObject({
      kind: SIGNAL_KIND_CANDIDATE,
      payload: { candidate: 'candidate:5001 1 UDP 2113937151 192.0.2.1 5001 typ host' },
    })

    fixture.route.push(answerSignal())
    await settle()
    expect(fixture.peer.remoteDescriptions).toEqual([
      { type: 'answer', sdp: 'remote-answer' },
    ])
    expect(fixture.peer.addedCandidates).toEqual([
      { candidate: 'remote-before-answer' },
    ])

    fixture.peer.raw.open()
    const channel = await opening
    expect(channel.state).toBe('open')
    fixture.route.push(candidateSignal('remote-after-answer'))
    await settle()
    expect(fixture.peer.addedCandidates.at(-1)).toEqual({
      candidate: 'remote-after-answer',
    })
    await channel.close()
  })

})

describe('browser receive buffer negotiation recovery', () => {
  it.each(['offer', 'local-description', 'remote-answer'] as const)(
    'uses ordinary recovery after an assisted %s failure without replaying signaling', async (stage) => {
      const fixture = assistedRecoveryFixture()
      const failure = new DOMException('Media description rejected', 'OperationError')
      if (stage === 'offer') fixture.first.offerOperation = Promise.reject(failure)
      if (stage === 'local-description') fixture.first.localDescriptionOperation = Promise.reject(failure)
      if (stage === 'remote-answer') fixture.first.remoteDescriptionOperation = Promise.reject(failure)
      const opening = fixture.factory.offer(fixture.route, fixture.controller.signal, fixture.observer)
      const rejected = expect(opening).rejects.toMatchObject({ cause: failure })
      if (stage === 'remote-answer') {
        await settle()
        fixture.route.push(answerSignal())
      }
      await rejected
      await settle()
      expect(fixture.route.sent.filter((message) => message.kind === SIGNAL_KIND_OFFER).length).toBeLessThanOrEqual(1)
      expect(fixture.first.closeCalls).toBe(1)
      expect(fixture.created()).toBe(1)
      expect(fixture.facts).toContainEqual(expect.objectContaining({ kind: 'receive-buffer', stage: 'disabled' }))

      // Another offer factory must inherit this session's downgrade.
      const nextFactory = new BrowserOfferChannelFactory({ peerConnections: fixture.connections,
        configuration: { iceServers: [] } })
      const route = new ControlledRoute()
      const retry = nextFactory.offer(route, fixture.controller.signal, fixture.observer)
      await settle()
      route.push(answerSignal())
      await settle()
      fixture.second.raw.open()
      const channel = await retry
      expect(channel.state).toBe('open')
      expect(fixture.second.transceiverCalls).toBe(0)
      expect(route.sent.filter((message) => message.kind === SIGNAL_KIND_OFFER)).toHaveLength(1)
      await channel.close()
    },
  )

  it.each(['cancellation', 'network', 'signaling', 'invalid-answer'] as const)(
    'does not blame %s on receive buffer compatibility', async (failure) => {
      const fixture = assistedRecoveryFixture()
      if (failure === 'cancellation') fixture.first.offerOperation = neverSettles()
      if (failure === 'signaling') fixture.route.failSends(new Error('Relay unavailable'))
      const opening = fixture.factory.offer(fixture.route, fixture.controller.signal, fixture.observer)
      const rejected = expect(opening).rejects.toBeInstanceOf(Error)
      await settle()
      if (failure === 'cancellation') fixture.controller.abort(new DOMException('Canceled', 'AbortError'))
      if (failure === 'network') fixture.first.fail()
      if (failure === 'invalid-answer') fixture.route.push({ kind: SIGNAL_KIND_ANSWER, payload: [] })
      await rejected
      await settle()
      expect(fixture.facts.filter((fact) => fact.kind === 'receive-buffer' && fact.stage === 'disabled')).toEqual([])
      const next = fixture.connections.create({}, () => undefined)
      expect(fixture.second.transceiverCalls).toBe(1)
      next.peer.close()
    },
  )

})

describe('browser offer lifecycle', () => {
  it('reports isolated negotiation milestones without collecting network endpoints', async () => {
    const fixture = negotiationFixture()
    const milestones: Array<{ readonly stage: string; readonly counts: CandidateCounts }> = []
    const snapshotCounts = (
      counts: CandidateCounts | (() => CandidateCounts),
    ): CandidateCounts => typeof counts === 'function' ? counts() : counts
    const observer: PeerOfferAttemptObserver = {
      offerCreated: (counts) => milestones.push({
        stage: 'offer-created',
        counts: snapshotCounts(counts),
      }),
      offerSent: (counts) => {
        milestones.push({ stage: 'offer-sent', counts: snapshotCounts(counts) })
        throw new Error('synthetic observer failure')
      },
      answerReceived: (counts) => milestones.push({
        stage: 'answer-received',
        counts: snapshotCounts(counts),
      }),
      dataChannelOpened: (counts) => {
        milestones.push({ stage: 'datachannel-open', counts: snapshotCounts(counts) })
      },
    }

    const opening = fixture.factory.offer(fixture.route, fixture.signal, observer)
    await settle()
    fixture.peer.emitCandidate('candidate:5002 1 UDP 2113937151 192.0.2.1 5002 typ host')
    fixture.route.push(candidateSignal('remote-observed'))
    fixture.route.push(answerSignal())
    await settle()
    fixture.peer.raw.open()
    const channel = await opening

    expect(milestones).toEqual([
      { stage: 'offer-created', counts: { localEmitted: 0, remoteAccepted: 0 } },
      { stage: 'offer-sent', counts: { localEmitted: 0, remoteAccepted: 0 } },
      { stage: 'answer-received', counts: { localEmitted: 1, remoteAccepted: 1 } },
      { stage: 'datachannel-open', counts: { localEmitted: 1, remoteAccepted: 1 } },
    ])
    expect(fixture.peer.statsCalls).toBe(1)
    expect(channel.pathRoute).toBe('direct')
    await channel.close()
  })

  it('follows live pair changes and loss without waiting for a statistics sample', async () => {
    const fixture = negotiationFixture()
    const channel = await openChannel(fixture)
    const routes: unknown[] = []
    const unsubscribe = channel.subscribePathRoute?.((route) => routes.push(route))
    fixture.peer.ice.select('relay')
    await settle()
    expect(channel.pathRoute).toBe('turn')
    fixture.peer.ice.select('srflx')
    await settle()
    expect(channel.pathRoute).toBe('direct')
    fixture.peer.ice.select(null)
    await settle()
    expect(channel.pathRoute).toBeUndefined()
    expect(routes).toEqual(['turn', 'direct', undefined])
    unsubscribe?.()
    await channel.close()
  })

  it.each(['direct', 'turn'] as const)('rejects a selected route that cannot serve a %s offer', async (expected) => {
    const fixture = negotiationFixture()
    const turn = { urls: ['turn:localhost'], username: 'user', credential: 'password' }
    fixture.peer.ice.select(expected === 'direct' ? 'relay' : 'host')
    const opening = fixture.factory.offer(fixture.route, fixture.signal, undefined, undefined, expected === 'turn' ? turn : undefined)
    const rejected = expect(opening).rejects.toBeInstanceOf(PeerNegotiationError)
    await establish(fixture)
    await rejected
    expect(fixture.peer.closeCalls).toBe(1)
  })

  it('admits a TURN offer when the selected remote candidate is peer-reflexive', async () => {
    const fixture = negotiationFixture()
    fixture.peer.ice.select('prflx', 'relay')
    const turn = { urls: ['turn:localhost'], username: 'user', credential: 'password' }
    const opening = fixture.factory.offer(fixture.route, fixture.signal, undefined, undefined, turn)
    await establish(fixture)
    const channel = await opening
    expect(channel.pathRoute).toBe('turn')
    await channel.close()
  })

  it('bounds remote candidates across the pre-description lifetime', async () => {
    const fixture = negotiationFixture(2)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.push(candidateSignal('candidate:5005 1 UDP 2113937151 192.0.2.1 5005 typ host'))
    fixture.route.push(candidateSignal('candidate:5006 1 UDP 2113937151 192.0.2.1 5006 typ host'))
    fixture.route.push(candidateSignal('three'))

    await expect(opening).rejects.toBeInstanceOf(CandidateLimitExceededError)
    expect(fixture.peer.closeCalls).toBe(1)
    expect(fixture.peer.raw.readyState).toBe('closed')
  })

  it('dedupes browser candidate callback replays before quota and event admission', async () => {
    const fixture = negotiationFixture(1)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()

    for (let index = 0; index < LOCAL_CANDIDATE_REPLAY_STRESS_COUNT; index += 1) {
      if (index % 2 === 0) fixture.peer.emitCandidate('candidate:5003 1 UDP 2113937151 192.0.2.1 5003 typ host')
      else fixture.peer.emitCandidateWithNullOptionals('candidate:5003 1 UDP 2113937151 192.0.2.1 5003 typ host')
    }
    await settle()
    expect(fixture.route.sent.filter((message) => (
      message.kind === SIGNAL_KIND_CANDIDATE
    ))).toEqual([
      {
        kind: SIGNAL_KIND_CANDIDATE,
        payload: {
          candidate: 'candidate:5003 1 UDP 2113937151 192.0.2.1 5003 typ host',
          sdpMid: null,
          sdpMLineIndex: null,
          usernameFragment: null,
        },
      },
    ])
    expect(fixture.peer.closeCalls).toBe(0)

    fixture.peer.emitCandidate('candidate:5004 1 UDP 2113937151 192.0.2.1 5004 typ host')
    await settle()
    expect(fixture.route.sent.filter((message) => message.kind === SIGNAL_KIND_CANDIDATE)).toHaveLength(1)

    await establish(fixture)
    const channel = await opening
    expect(channel.state).toBe('open')
    expect(fixture.peer.closeCalls).toBe(0)
    await channel.close()
  })

  it('cancels a hung browser SDP operation and closes both ownership layers', async () => {
    const fixture = negotiationFixture()
    fixture.peer.offerOperation = new Promise(() => undefined)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    fixture.controller.abort(new DOMException('cancel offer', 'AbortError'))

    await expect(opening).rejects.toMatchObject({ name: 'AbortError' })
    expect(fixture.peer.closeCalls).toBe(1)
    expect(fixture.peer.raw.readyState).toBe('closed')
  })

  it('uses parent-first cancellation to release a terminal-pending channel owner', async () => {
    const fixture = negotiationFixture()
    const channel = await openChannel(fixture)
    fixture.peer.raw.receiveText(TERMINAL_INTENT_CONTROL)
    await settle()

    let closeSettled = false
    const closing = channel.close().then(() => {
      closeSettled = true
    })
    await settle()
    expect(closeSettled).toBe(false)

    fixture.controller.abort(new DOMException('cancel terminal-pending peer', 'AbortError'))
    await Promise.all([closing, channel.done])
    expect(closeSettled).toBe(true)
    expect(fixture.peer.closeCalls).toBe(1)
  })

  it.each(FATAL_WAIT_MATRIX)(
    'interrupts a pending $waitKind wait when callback reports $fatal.fatalName',
    async ({ waitKind, fatal }) => {
      const state = await beginFatalWait(waitKind, fatal.maximumCandidates)
      const openingFailure = state.phase === 'opening'
        ? state.opening.then(
          () => new Error('fatal negotiation unexpectedly opened a channel'),
          (reason: unknown) => reason,
        )
        : undefined

      const extra = fatal.trigger(state.fixture)
      // Direct browser callbacks own the parent before promise continuations run.
      expect(state.fixture.peer.closeCalls).toBe(1)
      expect(state.fixture.peer.raw.readyState).toBe('closed')

      const laterAbort = new DOMException('later caller cancellation', 'AbortError')
      state.fixture.controller.abort(laterAbort)
      const reason = state.phase === 'opening'
        ? await openingFailure
        : await settleEstablishedFatalWait(state)

      const owner = peerOwnerCause(reason)
      expect(owner).toBeInstanceOf(fatal.errorType)
      expect(owner).toMatchObject({ message: expect.stringMatching(fatal.expectedMessage) })
      expect(reasonMessageContains(reason, laterAbort.message)).toBe(false)
      expect(extra?.closeCalls).toBe(extra === undefined ? undefined : 1)
      expect(state.fixture.peer.closeCalls).toBe(1)
      expect(state.fixture.peer.lifecycle).toEqual(['peer-close', 'datachannel-close'])
      expect(state.fixture.route.cancelCalls).toBe(1)
      if (waitKind === 'signaling') {
        const operationSignal = state.fixture.route.sendSignals.at(-1)
        expect(operationSignal?.aborted).toBe(true)
        expect(operationSignal?.reason).toBe(owner)
      }
    },
  )

  it('keeps caller cancellation as owner when it wins the callback race', async () => {
    const state = await beginFatalWait('ICE', MAX_ICE_CANDIDATES_PER_PEER)
    if (state.phase !== 'established') {
      throw new Error('ICE wait must have an established channel')
    }
    const cancellation = new DOMException('caller won the race', 'AbortError')
    state.fixture.controller.abort(cancellation)
    const extra = state.fixture.peer.emitUnexpectedDataChannel()
    const reason = await settleEstablishedFatalWait(state)

    expect(peerOwnerCause(reason)).toBe(cancellation)
    expect(reasonContains(reason, UnexpectedDataChannelError)).toBe(false)
    expect(extra.closeCalls).toBe(1)
    expect(state.fixture.peer.closeCalls).toBe(1)
    expect(state.fixture.route.cancelCalls).toBe(1)
  })

  it('interrupts a pending operation when the bounded event queue overflows', async () => {
    const state = await beginFatalWait('ICE', 1)
    if (state.phase !== 'established') {
      throw new Error('ICE wait must have an established channel')
    }
    const overflowInputs = 32
    for (let index = 0; index < overflowInputs; index += 1) {
      state.fixture.route.push(candidateSignal(`queued-${index}`))
    }
    await settle(overflowInputs * 2)
    expect(state.fixture.peer.closeCalls).toBe(1)

    const laterAbort = new DOMException('later overflow cleanup', 'AbortError')
    state.fixture.controller.abort(laterAbort)
    const reason = await settleEstablishedFatalWait(state)
    expect(peerOwnerCause(reason)).toMatchObject({
      name: 'PeerNegotiationError',
      message: expect.stringMatching(/event queue is full/u),
    })
    expect(reasonMessageContains(reason, laterAbort.message)).toBe(false)
    expect(state.fixture.peer.lifecycle).toEqual(['peer-close', 'datachannel-close'])
    expect(state.fixture.route.cancelCalls).toBe(1)
  })

  it('rejects every remote-created DataChannel before and after Open', async () => {
    const early = negotiationFixture()
    const earlyOpening = early.factory.offer(early.route, early.signal)
    await settle()
    const earlyExtra = early.peer.emitUnexpectedDataChannel()
    await expect(earlyOpening).rejects.toBeInstanceOf(UnexpectedDataChannelError)
    expect(earlyExtra.closeCalls).toBe(1)
    expect(early.peer.closeCalls).toBe(1)

    const established = negotiationFixture()
    const channel = await openChannel(established)
    const lateExtra = established.peer.emitUnexpectedDataChannel()
    await channel.done
    expect(lateExtra.closeCalls).toBe(1)
    expect(reasonContains(channel.reason, UnexpectedDataChannelError)).toBe(true)
    expect(established.peer.closeCalls).toBe(1)
  })

  it('rejects signaling loss before Open but preserves an established channel', async () => {
    const early = negotiationFixture()
    const earlyOpening = early.factory.offer(early.route, early.signal)
    await settle()
    early.route.close()
    await expect(earlyOpening).rejects.toThrow(/signaling closed before DataChannel Open/u)

    const established = negotiationFixture()
    const opening = established.factory.offer(established.route, established.signal)
    await establish(established)
    const channel = await opening
    established.route.close()
    await settle()
    expect(channel.state).toBe('open')
    expect(established.peer.closeCalls).toBe(0)
    await channel.close()
    await settle()
    expect(established.peer.closeCalls).toBe(1)
  })

  it('treats post-Open protocol violations as fatal', async () => {
    const duplicate = negotiationFixture()
    const duplicateChannel = await openChannel(duplicate)
    duplicate.route.push(answerSignal())
    await duplicateChannel.done
    expect(duplicate.peer.closeCalls).toBe(1)
  })

  it('prunes local candidate overflow before Open without closing negotiation', async () => {
    const overflow = negotiationFixture(1)
    const facts: PeerProviderFact[] = []
    const observer: PeerOfferAttemptObserver = {
      offerCreated() {}, offerSent() {}, answerReceived() {}, dataChannelOpened() {},
      providerFact: (fact) => { facts.push(fact) },
    }
    const opening = overflow.factory.offer(overflow.route, overflow.signal, observer)
    await settle()
    overflow.peer.emitCandidate('candidate:5005 1 UDP 2113937151 192.0.2.1 5005 typ host')
    overflow.peer.emitCandidate('candidate:5006 1 UDP 2113937151 192.0.2.1 5006 typ host')
    await settle()
    expect(overflow.route.sent.filter((message) => (
      message.kind === SIGNAL_KIND_CANDIDATE
    ))).toEqual([
      expect.objectContaining({
        payload: expect.objectContaining({
          candidate: 'candidate:5005 1 UDP 2113937151 192.0.2.1 5005 typ host',
        }),
      }),
    ])
    expect(
      facts
        .filter((fact) => fact.kind === 'candidate')
        .map((fact) => fact.disposition),
    ).toEqual(['accepted', 'budget'])

    await establish(overflow)
    const overflowChannel = await opening
    expect(overflowChannel.state).toBe('open')
    expect(overflow.peer.closeCalls).toBe(0)
    await overflowChannel.close()
  })

  it('fails typed on invalid browser and signaling boundaries', async () => {
    const constructionFailure = new Error('synthetic PeerConnection construction failure')
    const construction = new BrowserOfferChannelFactory({
      peerConnections: new BrowserPeerConnections({ createPeerConnection: () => {
        throw constructionFailure
      } }),
    })
    await expect(construction.offer(
      new ControlledRoute(),
      new AbortController().signal,
    )).rejects.toMatchObject({
      name: 'PeerNegotiationError',
      cause: constructionFailure,
    })

    const candidate = negotiationFixture()
    const candidateOpening = candidate.factory.offer(candidate.route, candidate.signal)
    await settle()
    candidate.peer.emitBrokenCandidate()
    await expect(candidateOpening).rejects.toMatchObject({ name: 'PeerNegotiationError' })

    const invalid = negotiationFixture()
    const invalidOpening = invalid.factory.offer(invalid.route, invalid.signal)
    await settle()
    invalid.route.push({ kind: SIGNAL_KIND_ANSWER, payload: [] })
    await expect(invalidOpening).rejects.toBeInstanceOf(PeerNegotiationError)

    const failed = negotiationFixture()
    const failedOpening = failed.factory.offer(failed.route, failed.signal)
    await settle()
    failed.peer.fail()
    await expect(failedOpening).rejects.toThrow(/failed state/u)
  })
})

describe('browser candidate signaling isolation', () => {
  it('keeps an open DataChannel alive and disables signaling when a pre-publish candidate send fails', async () => {
    const fixture = negotiationFixture()
    fixture.peer.ice.select(null)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.push(answerSignal())
    await settle()
    fixture.peer.raw.open()
    await settle()

    fixture.route.failSends(new Error('relay signaling lost'))
    fixture.peer.emitCandidate('candidate:5007 1 UDP 2113937151 192.0.2.1 5007 typ host')
    await settle()

    expect(fixture.route.failedSendCalls).toBe(1)
    expect(fixture.route.cancelCalls).toBe(1)
    expect(fixture.peer.closeCalls).toBe(0)

    fixture.peer.emitCandidate('candidate:5013 1 UDP 2113937151 192.0.2.1 5013 typ host')
    await settle()
    expect(fixture.route.failedSendCalls).toBe(1)

    fixture.peer.ice.select('host')
    const channel = await opening
    expect(channel.state).toBe('open')
    expect(fixture.peer.closeCalls).toBe(0)
    await channel.close()
  })

  it('reconciles native Open before a same-turn signaling write failure', async () => {
    const fixture = negotiationFixture()
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.push(answerSignal())
    await settle()
    fixture.route.failSends(new Error('same-turn relay loss'))

    fixture.peer.raw.open()
    fixture.peer.emitCandidate('candidate:5008 1 UDP 2113937151 192.0.2.1 5008 typ host')
    const channel = await opening
    await settle()
    expect(fixture.route.failedSendCalls).toBe(1)
    expect(channel.state).toBe('open')
    expect(fixture.peer.closeCalls).toBe(0)
    await channel.close()
  })

  it('publishes the open channel while candidate signaling remains blocked', async () => {
    const fixture = negotiationFixture()
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    let published: OpenedPeerChannel | undefined
    opening.then((channel) => { published = channel }).catch(() => undefined)
    try {
      await settle()
      fixture.route.push(answerSignal())
      await settle()
      fixture.route.sendOperation = neverSettles()
      fixture.peer.emitCandidate('candidate:5011 1 UDP 2113937151 192.0.2.1 5011 typ host')
      await settle()
      expect(fixture.route.sent.at(-1)?.kind).toBe(SIGNAL_KIND_CANDIDATE)
      fixture.peer.emitCandidate('candidate:5012 1 UDP 2113937151 192.0.2.1 5012 typ host')
      await settle()
      expect(fixture.route.sent).toHaveLength(2)

      fixture.peer.raw.open()
      await settle()
      expect(published?.state).toBe('open')
    } finally {
      fixture.controller.abort()
      await opening.catch(() => undefined)
      await published?.done
    }
    expect(fixture.route.sent).toHaveLength(2)
    expect(fixture.route.sendSignals.at(-1)?.aborted).toBe(true)
  })
})

describe('browser peer route readiness', () => {
  it('opens on the live pair while statistics are pending and ignores a later empty snapshot', async () => {
    const fixture = negotiationFixture()
    let completeStats!: (report: RTCStatsReport) => void
    fixture.peer.statsOperation = new Promise((resolve) => { completeStats = resolve })
    const channel = await openChannel(fixture)
    expect(channel.pathRoute).toBe('direct')
    const changes: unknown[] = []
    channel.subscribePathRoute?.((route) => changes.push(route))
    completeStats(new Map() as unknown as RTCStatsReport)
    await settle()
    expect(channel.pathRoute).toBe('direct')
    expect(changes).toEqual([])
    await channel.close()
  })

  it('waits for a live route when DataChannel open precedes pair visibility', async () => {
    const fixture = negotiationFixture()
    fixture.peer.ice.select(null)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    let resolved = false
    const observedOpening = opening.then((channel) => { resolved = true; return channel })
    await settle()
    fixture.route.push(answerSignal())
    await settle()
    fixture.peer.raw.open()
    await settle()
    expect(resolved).toBe(false)
    fixture.peer.ice.select('host')
    const channel = await observedOpening
    expect(channel.pathRoute).toBe('direct')
    await channel.close()
  })

  it('joins cancellation while an open DataChannel has no selected route', async () => {
    const fixture = negotiationFixture()
    fixture.peer.ice.select(null)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    const cancellation = new DOMException('route discovery cancelled', 'AbortError')
    const rejected = expect(opening).rejects.toBe(cancellation)
    await settle()
    fixture.route.push(answerSignal())
    await settle()
    fixture.peer.raw.open()
    await settle()
    fixture.controller.abort(cancellation)
    await rejected
    expect(fixture.peer.closeCalls).toBe(1)
  })
})

describe('browser ICE gathering completion', () => {
  it('treats Firefox end-of-candidates as completion rather than a wire candidate', async () => {
    const fixture = negotiationFixture(1)
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()

    fixture.peer.emitEndOfCandidates()
    fixture.peer.emitCandidate('candidate:5009 1 UDP 2113937151 192.0.2.1 5009 typ host')
    await settle()

    expect(fixture.route.sent.filter((message) => (
      message.kind === SIGNAL_KIND_CANDIDATE
    ))).toEqual([
      expect.objectContaining({
        payload: expect.objectContaining({ candidate: 'candidate:5009 1 UDP 2113937151 192.0.2.1 5009 typ host' }),
      }),
    ])
    await establish(fixture)
    const channel = await opening
    expect(channel.state).toBe('open')
    expect(fixture.peer.closeCalls).toBe(0)
    await channel.close()
  })

  it('stops local candidate emission and aborts in-flight candidate send on DataChannel Open', async () => {
    const fixture = negotiationFixture()
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.push(answerSignal())
    await settle()

    fixture.route.sendOperation = neverSettles()
    fixture.peer.emitCandidate('candidate:5011 1 UDP 2113937151 192.0.2.1 5011 typ host')
    await settle()
    const inflightSignal = fixture.route.sendSignals.at(-1)
    expect(inflightSignal?.aborted).toBe(false)

    fixture.peer.raw.open()
    const channel = await opening
    expect(channel.state).toBe('open')
    expect(fixture.peer.closeCalls).toBe(0)
    // Open stops outbound local trickle candidates without canceling the peer_offer
    // operation prematurely before authenticated lane admission finishes.
    expect(fixture.route.cancelCalls).toBe(0)
    expect(inflightSignal?.aborted).toBe(true)

    fixture.peer.emitCandidate('candidate:5012 1 UDP 2113937151 192.0.2.1 5012 typ host')
    await settle()
    expect(fixture.route.sent.filter((message) => (
      message.kind === SIGNAL_KIND_CANDIDATE
    ))).toHaveLength(1)
    await channel.close()
  })
})

async function beginFatalWait(
  waitKind: FatalWaitKind,
  maximumCandidates: number,
): Promise<InFlightFatalWait> {
  const fixture = negotiationFixture(maximumCandidates)
  if (waitKind === 'SDP') {
    fixture.peer.remoteDescriptionOperation = neverSettles()
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.push(answerSignal())
    await settle()
    expect(fixture.peer.remoteDescriptions).toHaveLength(1)

    // Native Open may race an SDP continuation; the owner still cannot publish
    // until the serialized answer operation completes.
    fixture.peer.raw.open()
    fixture.peer.raw.receiveText(TERMINAL_INTENT_CONTROL)
    await settle()
    return { phase: 'opening', fixture, opening }
  }
  if (waitKind === 'signaling') {
    const opening = fixture.factory.offer(fixture.route, fixture.signal)
    await settle()
    fixture.route.sendOperation = neverSettles()
    fixture.peer.emitCandidate('candidate:5010 1 UDP 2113937151 192.0.2.1 5010 typ host')
    await settle()
    expect(fixture.route.sent.at(-1)).toMatchObject({
      kind: SIGNAL_KIND_CANDIDATE,
      payload: { candidate: 'candidate:5010 1 UDP 2113937151 192.0.2.1 5010 typ host' },
    })
    return { phase: 'opening', fixture, opening }
  }

  const channel = await openChannel(fixture)
  fixture.peer.addCandidateOperation = neverSettles()
  fixture.route.push(candidateSignal('pending-ICE'))
  await settle()
  expect(fixture.peer.addedCandidates.at(-1)).toEqual({ candidate: 'pending-ICE' })

  fixture.peer.raw.receiveText(TERMINAL_INTENT_CONTROL)
  let closeSettled = false
  const closing = channel.close().then(() => {
    closeSettled = true
  })
  await settle()
  expect(closeSettled).toBe(false)
  return { phase: 'established', fixture, channel, closing }
}

async function settleEstablishedFatalWait(
  state: Extract<InFlightFatalWait, { readonly phase: 'established' }>,
): Promise<unknown> {
  await Promise.all([state.closing, state.channel.done])
  return state.channel.reason
}

function peerOwnerCause(reason: unknown): unknown {
  return reason instanceof AggregateError ? reason.cause : reason
}

function reasonMessageContains(reason: unknown, message: string): boolean {
  if (reason instanceof AggregateError) {
    return reason.errors.some((nested: unknown) => reasonMessageContains(nested, message)) ||
      reasonMessageContains(reason.cause, message)
  }
  if (!(reason instanceof Error)) {
    return false
  }
  return reason.message.includes(message) || reasonMessageContains(reason.cause, message)
}

function neverSettles<T>(): Promise<T> {
  return new Promise(() => undefined)
}

async function establish(fixture: ReturnType<typeof negotiationFixture>): Promise<void> {
  await settle()
  fixture.route.push(answerSignal())
  await settle()
  fixture.peer.raw.open()
}

async function openChannel(fixture: ReturnType<typeof negotiationFixture>) {
  const opening = fixture.factory.offer(fixture.route, fixture.signal)
  await establish(fixture)
  return opening
}

function negotiationFixture(maxCandidates?: number) {
  const peer = new FakeNegotiationPeer()
  const route = new ControlledRoute()
  const controller = new AbortController()
  const factory = new BrowserOfferChannelFactory({
    configuration: { iceServers: [] },
    ...(maxCandidates === undefined ? {} : { maxCandidates }),
    peerConnections: new BrowserPeerConnections({ createPeerConnection: () => peer.asPeer() }),
  })
  return { peer, route, controller, signal: controller.signal, factory }
}

function assistedRecoveryFixture() {
  const first = new FakeNegotiationPeer()
  const second = new FakeNegotiationPeer()
  let created = 0
  const connections = new BrowserPeerConnections({
    browser: { userAgentData: { brands: [{ brand: 'Chromium' }], platform: 'Windows', mobile: false } },
    createPeerConnection: () => [first, second][created++]!.asPeer(),
  })
  const facts: PeerProviderFact[] = []
  const observer: PeerOfferAttemptObserver = {
    offerCreated() {}, offerSent() {}, answerReceived() {}, dataChannelOpened() {},
    providerFact: (fact) => { facts.push(fact) },
  }
  return { first, second, connections, created: () => created, facts, observer,
    factory: new BrowserOfferChannelFactory({ peerConnections: connections, configuration: { iceServers: [] } }),
    route: new ControlledRoute(), controller: new AbortController() }
}

function answerSignal(): ConnectivitySignal {
  return {
    kind: SIGNAL_KIND_ANSWER,
    payload: { type: 'answer', sdp: 'remote-answer' },
  }
}

function candidateSignal(candidate: string): ConnectivitySignal {
  return { kind: SIGNAL_KIND_CANDIDATE, payload: { candidate } }
}

class ControlledRoute implements SignalingRoute {
  readonly messages: ReadableStream<ConnectivitySignal>
  readonly sent: ConnectivitySignal[] = []
  readonly sendSignals: AbortSignal[] = []
  sendOperation: Promise<void> | undefined
  cancelCalls = 0
  failedSendCalls = 0
  #controller!: ReadableStreamDefaultController<ConnectivitySignal>
  #sendFailure: unknown

  constructor() {
    this.messages = new ReadableStream({
      start: (controller) => {
        this.#controller = controller
      },
      cancel: () => {
        this.cancelCalls += 1
      },
    })
  }

  send(signal: ConnectivitySignal, abort?: AbortSignal): Promise<void> {
    abort?.throwIfAborted()
    if (this.#sendFailure !== undefined) {
      this.failedSendCalls += 1
      return Promise.reject(this.#sendFailure)
    }
    this.sent.push(structuredClone(signal))
    if (abort !== undefined) {
      this.sendSignals.push(abort)
    }
    return this.sendOperation ?? Promise.resolve()
  }

  push(signal: ConnectivitySignal): void {
    this.#controller.enqueue(structuredClone(signal))
  }

  close(): void {
    this.#controller.close()
  }

  failSends(error: unknown): void {
    this.#sendFailure = error
  }
}

class FakeSelectedPairTransport extends EventTarget {
  #localType: RTCIceCandidateType = 'host'
  #remoteType: RTCIceCandidateType | null = 'host'

  getSelectedCandidatePair(): RTCIceCandidatePair | null {
    return this.#remoteType === null ? null : {
      local: { type: this.#localType },
      remote: { type: this.#remoteType },
    } as RTCIceCandidatePair
  }

  select(remoteType: RTCIceCandidateType | null, localType: RTCIceCandidateType = 'host'): void {
    this.#localType = localType
    this.#remoteType = remoteType
    this.dispatchEvent(new Event('selectedcandidatepairchange'))
  }
}

class FakeNegotiationPeer extends EventTarget {
  readonly raw = new FakeRTCDataChannel({ readyState: 'connecting' })
  readonly ice = new FakeSelectedPairTransport()
  readonly sctp = { maxMessageSize: 256 * 1024, transport: { iceTransport: this.ice } }
  readonly remoteDescriptions: RTCSessionDescriptionInit[] = []
  readonly addedCandidates: RTCIceCandidateInit[] = []
  connectionState: RTCPeerConnectionState = 'new'
  localDescription: RTCSessionDescription | null = null
  offerOperation: Promise<RTCSessionDescriptionInit> | undefined
  localDescriptionOperation: Promise<void> | undefined
  remoteDescriptionOperation: Promise<void> | undefined
  transceiverCalls = 0
  readonly transceiver = { currentDirection: 'recvonly' }
  addCandidateOperation: Promise<void> | undefined
  readonly lifecycle: string[] = []
  closeCalls = 0
  statsCalls = 0
  statsOperation: Promise<RTCStatsReport> | undefined
  readonly stats = new Map<string, Record<string, unknown>>([
    ['transport-1', {
      id: 'transport-1',
      type: 'transport',
      selectedCandidatePairId: 'pair-1',
    }],
    ['pair-1', {
      id: 'pair-1',
      type: 'candidate-pair',
      localCandidateId: 'local-1',
      remoteCandidateId: 'remote-1',
      nominated: true,
      state: 'succeeded',
    }],
    ['local-1', {
      id: 'local-1',
      type: 'local-candidate',
      candidateType: 'host',
      protocol: 'udp',
      address: '192.0.2.1',
      port: 5_001,
    }],
    ['remote-1', {
      id: 'remote-1',
      type: 'remote-candidate',
      candidateType: 'host',
      protocol: 'udp',
      address: '192.0.2.2',
      port: 5_002,
    }],
  ])

  constructor() {
    super()
    this.raw.addEventListener('close', () => this.lifecycle.push('datachannel-close'))
  }

  createDataChannel(): RTCDataChannel {
    return this.raw.asDataChannel()
  }

  addTransceiver(): RTCRtpTransceiver {
    this.transceiverCalls += 1
    return this.transceiver as RTCRtpTransceiver
  }

  createOffer(): Promise<RTCSessionDescriptionInit> {
    return this.offerOperation ?? Promise.resolve({ type: 'offer', sdp: 'local-offer' })
  }

  setLocalDescription(description?: RTCLocalSessionDescriptionInit): Promise<void> {
    const value = description ?? { type: 'offer', sdp: 'local-offer' }
    this.localDescription = descriptionObject(value.type ?? 'offer', value.sdp ?? '')
    return this.localDescriptionOperation ?? Promise.resolve()
  }

  setRemoteDescription(description: RTCSessionDescriptionInit): Promise<void> {
    this.remoteDescriptions.push(structuredClone(description))
    return this.remoteDescriptionOperation ?? Promise.resolve()
  }

  addIceCandidate(candidate?: RTCIceCandidateInit | null): Promise<void> {
    if (candidate !== undefined && candidate !== null) {
      this.addedCandidates.push(structuredClone(candidate))
    }
    return this.addCandidateOperation ?? Promise.resolve()
  }

  getStats(): Promise<RTCStatsReport> {
    this.statsCalls += 1
    return this.statsOperation ?? Promise.resolve(this.stats as unknown as RTCStatsReport)
  }

  close(): void {
    this.closeCalls += 1
    if (this.connectionState === 'closed') {
      return
    }
    this.lifecycle.push('peer-close')
    this.connectionState = 'closed'
    this.raw.remoteClose()
    this.dispatchEvent(new Event('connectionstatechange'))
  }

  emitUnexpectedDataChannel(): FakeRTCDataChannel {
    const channel = new FakeRTCDataChannel({ readyState: 'connecting' })
    const event = new Event('datachannel')
    Object.defineProperty(event, 'channel', { value: channel.asDataChannel() })
    this.dispatchEvent(event)
    return channel
  }

  emitBrokenCandidate(): void {
    const value = {
      candidate: 'broken',
      toJSON: () => {
        throw new Error('synthetic candidate serialization failure')
      },
    } as unknown as RTCIceCandidate
    const event = new Event('icecandidate')
    Object.defineProperty(event, 'candidate', { value })
    this.dispatchEvent(event)
  }

  emitCandidate(candidate: string): void {
    this.#emitCandidate({ candidate })
  }

  emitCandidateWithNullOptionals(candidate: string): void {
    this.#emitCandidate({
      candidate,
      sdpMid: null,
      sdpMLineIndex: null,
      usernameFragment: null,
    })
  }

  emitEndOfCandidates(): void {
    this.#emitCandidate({
      candidate: '',
      sdpMid: 'data',
      sdpMLineIndex: 0,
      usernameFragment: 'gathering-complete',
    })
  }

  #emitCandidate(serialized: RTCIceCandidateInit): void {
    const value = {
      candidate: serialized.candidate,
      toJSON: () => structuredClone(serialized),
    } as RTCIceCandidate
    const event = new Event('icecandidate')
    Object.defineProperty(event, 'candidate', { value })
    this.dispatchEvent(event)
  }

  fail(): void {
    this.connectionState = 'failed'
    this.dispatchEvent(new Event('connectionstatechange'))
  }

  asPeer(): RTCPeerConnection {
    return this as unknown as RTCPeerConnection
  }
}

function descriptionObject(
  type: RTCSdpType,
  sdp: string,
): RTCSessionDescription {
  return {
    type,
    sdp,
    toJSON: () => ({ type, sdp }),
  }
}

function reasonContains(reason: unknown, errorType: new (...args: never[]) => Error): boolean {
  if (reason instanceof errorType) {
    return true
  }
  return reason instanceof AggregateError &&
    reason.errors.some((nested: unknown) => reasonContains(nested, errorType))
}

async function settle(turns = 12): Promise<void> {
  for (let turn = 0; turn < turns; turn += 1) {
    await Promise.resolve()
  }
}
