import { FakeSession, TrackedRelay, FakeSessionFactory, deferred, identity, core, supervisorFixture, descriptor } from './v2-supervisor-fixture'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { FileGeometry } from '../../src/content/geometry'
import {
  BlockLaneAttemptsError,
  type BlockDemand,
  type BlockDispatchObservation,
  type BlockLane,
  type BlockRouteEligibility,
} from '../../src/content/broker'
import { BlockInactivityTimeoutError } from '../../src/content/scheduling/block-response-wait'
import { SystemWakeMonitor } from '../../src/receiver/recovery-wake'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import type { Suite02CapabilityKey } from '../../src/crypto/suite02-link'
import {
  ConnectivityRouteAuthority,
  type ContentLaneAdmissionObservation,
} from '../../src/connectivity/receiver-policy'
import { CandidateLimitExceededError } from '../../src/connectivity/errors'
import type { PeerAttemptTraceEvent } from '../../src/connectivity/diagnostics'
import {
  BrowserSessionFactory,
  type AttachedRelay,
  type ProtocolGenerationCore,
} from '../../src/receiver/session-factory'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { StaleShareInstanceError } from '../../src/receiver/recovery-failure'
import { ReceiverReconnectSupervisor } from '../../src/receiver/supervisor'
import { systemReconnectClock } from '../../src/receiver/recovery-clock'
import type { ReceiverSessionRuntime } from '../../src/session/runtime'
import { SessionRuntimeError } from '../../src/session/runtime-types'

const ALL_BLOCK_ROUTES: BlockRouteEligibility = Object.freeze({
  active: true,
  allows: () => true,
  assertActive: () => undefined,
  subscribe: () => () => undefined,
})

afterEach(() => vi.useRealTimers())

const blockDescriptor: FileRevisionDescriptor = Object.freeze({
  shareInstance: identity(70),
  shareInstanceId: 'dispatch-share',
  fileId: identity(71),
  fileIdText: 'dispatch-file',
  fileRevision: identity(72),
  fileRevisionText: 'dispatch-revision',
  exactSize: 2n,
  geometry: new FileGeometry(2n, 1n),
})

function blockDemand(localBlockIndex: bigint): BlockDemand {
  return { descriptor: blockDescriptor, leaseId: identity(73), localBlockIndex }
}

class ImmediateBlockLane implements BlockLane {
  readonly id: number

  constructor(id: number) {
    this.id = id
  }

  fetchBlock(demand: BlockDemand): Promise<BlockRecord> {
    return Promise.resolve({
      descriptor: blockDescriptor,
      localBlockIndex: demand.localBlockIndex,
      data: Uint8Array.of(this.id),
    })
  }
}


async function dispatchOnCurrentGeneration(
  supervisor: ReceiverReconnectSupervisor,
  laneId: number,
  localBlockIndex: bigint,
): Promise<void> {
  await supervisor.execute(undefined, async (generation) => {
    for (const currentLaneId of generation.lanes.laneIds()) generation.lanes.remove(currentLaneId)
    generation.lanes.add(new ImmediateBlockLane(laneId), 'application-relay', 0)
    await generation.lanes.fetch(
      blockDemand(localBlockIndex),
      ALL_BLOCK_ROUTES,
      new AbortController().signal,
    )
  })
}

async function flushReconciliation(): Promise<void> {
  for (let turn = 0; turn < 16; turn += 1) await Promise.resolve()
}

it('keeps download identity across generation changes and releases its bounded ledger on close', async () => {
  const initial = new FakeSession([1])
  const { supervisor } = supervisorFixture(initial, new TrackedRelay(1))
  supervisor.pathActivity.admitted(supervisor.generationId, { laneId: 9, laneEpoch: 2, route: 'direct' })
  const activation = supervisor.beginConnectivity('download')
  const metrics = supervisor.downloadMetrics(activation.routes)!
  expect(metrics.snapshot().first_direct_elapsed_ms).toBe(0)
  const downloadId = metrics.snapshot().download_id
  supervisor.pathActivity.detached(supervisor.generationId, { laneId: 9, laneEpoch: 1, route: 'direct' })
  expect(metrics.snapshot().first_direct_elapsed_ms).toBe(0)
  supervisor.pathActivity.generationInstalled(supervisor.generationId + 1)
  expect(supervisor.downloadMetrics(activation.routes)?.snapshot().download_id).toBe(downloadId)
  activation.close()
  expect(metrics.snapshot().final).toBe(true)
  expect(supervisor.downloadMetrics(activation.routes)).toBeUndefined()
  await supervisor.close()
})

describe('v2 receiver reconnect supervisor', () => {
  it('publishes multiple admitted relay channels and removes a detached channel', async () => {
    const session = new FakeSession([1])
    const { supervisor } = supervisorFixture(session, new TrackedRelay(1))
    const observe = vi.fn()
    supervisor.pathActivity.subscribe(observe)
    expect(observe.mock.lastCall?.[0].lanes).toEqual([])
    const activation = supervisor.beginConnectivity('download')
    expect(observe.mock.lastCall?.[0].lanes).toEqual([
      { laneId: 1, laneEpoch: 0, route: 'application-relay', recentContent: false },
    ])
    session.attach(7)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))
    expect(observe.mock.lastCall?.[0].lanes).toEqual([
      { laneId: 1, laneEpoch: 0, route: 'application-relay', recentContent: false },
      { laneId: 7, laneEpoch: 1, route: 'application-relay', recentContent: false },
    ])
    session.detach(7)
    expect(observe.mock.lastCall?.[0].lanes).toHaveLength(1)
    activation.close()
    await supervisor.close()
    expect(observe.mock.lastCall?.[0].lanes).toEqual([])
  })

  it('dispatches relay content while the peer offer remains pending', async () => {
    const session = new FakeSession([1])
    const relay = new TrackedRelay(1)
    const factory = new FakeSessionFactory()
    const dispatches: BlockDispatchObservation[] = []
    let offerCalls = 0
    let offerAborts = 0
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(session, relay),
      sessionFactory: factory,
      randomBytes: (length) => new Uint8Array(length).fill(11),
      offersFactory: () => ({
        offer: (_route, signal) => {
          offerCalls += 1
          return new Promise((_resolve, reject) => {
            const abort = () => {
              offerAborts += 1
              reject(signal.reason)
            }
            signal.addEventListener('abort', abort, { once: true })
            if (signal.aborted) abort()
          })
        },
      }),
      nativePeerUsable: () => true,
      onBlockDispatched: (observation) => dispatches.push(observation),
    })

    const activation = supervisor.beginConnectivity('download')

    expect(supervisor.contentLaneCount(activation.routes)).toBe(1)
    await flushReconciliation()
    expect(offerCalls).toBe(1)
    await supervisor.execute(undefined, async (generation) => {
      expect(generation.lanes.laneIds()).toEqual([1])
      generation.lanes.remove(1)
      generation.lanes.add(new ImmediateBlockLane(1), 'application-relay', 0)
      const block = await generation.lanes.fetch(
        blockDemand(0n),
        activation.routes,
        new AbortController().signal,
      )
      expect(block.data).toEqual(Uint8Array.of(1))
    })
    expect(dispatches).toMatchObject([{ route: 'application-relay', laneId: 1 }])

    activation.close()
    await flushReconciliation()
    expect(offerAborts).toBe(0)
    expect(supervisor.generationId).toBe(1)
    expect(factory.connectFreshCalls).toBe(0)
    await supervisor.close()
  })

  it('projects connectivity attempt diagnostics through the generation boundary', async () => {
    const session = new FakeSession([1])
    const relay = new TrackedRelay(1)
    const factory = new FakeSessionFactory()
    const diagnostics: PeerAttemptTraceEvent[] = []
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(session, relay),
      sessionFactory: factory,
      randomBytes: (length) => new Uint8Array(length).fill(12),
      offersFactory: () => ({
        offer: async () => { throw new Error('synthetic observed peer failure') },
      }),
      nativePeerUsable: () => true,
      connectivityTrace: { current: (event) => {
        if (event.eventName === 'peer_attempt') diagnostics.push(event)
      } },
    })

    const activation = supervisor.beginConnectivity('preview')
    await flushReconciliation()

    expect(diagnostics.filter((event) => event.stage !== 'provider-fact').map((event) => event.stage)).toEqual([
      'started',
      'negotiation-deadline-armed',
      'failed',
    ])
    expect(diagnostics.at(-1)).toMatchObject({
      failedAtStage: 'offer-created',
      typedErrorCode: 'signaling-contract',
    })

    activation.close()
    await supervisor.close()
  })

  it('preserves lane-admission observations across generation replacement', async () => {
    const firstSession = new FakeSession([1])
    const firstRelay = new TrackedRelay(1)
    const secondSession = new FakeSession([10])
    const secondRelay = new TrackedRelay(10)
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => core(secondSession, secondRelay)
    const observations: ContentLaneAdmissionObservation[] = []
    const { supervisor } = supervisorFixture(
      firstSession,
      firstRelay,
      factory,
      descriptor(),
      (observation) => observations.push(observation),
    )
    const download = supervisor.connectivity.begin('download')

    expect(observations).toEqual([{ laneId: 1, laneEpoch: 0, route: 'application-relay' }])
    firstSession.detach(1)
    await flushReconciliation()

    expect(supervisor.generationId).toBe(2)
    expect(supervisor.protocolSessionIdentity.copyBytes()).toEqual(
      secondSession.protocolSessionIdentity.copyBytes(),
    )
    expect(observations).toEqual([
      { laneId: 1, laneEpoch: 0, route: 'application-relay' },
      { laneId: 10, laneEpoch: 0, route: 'application-relay' },
    ])

    download.close()
    await supervisor.close()
  })

  it('allocates fresh peer recovery identities and budgets for a replacement generation', async () => {
    const firstSession = new FakeSession([1])
    const firstRelay = new TrackedRelay(1)
    const secondSession = new FakeSession([10])
    const secondRelay = new TrackedRelay(10)
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => core(secondSession, secondRelay)
    const milestones: PeerAttemptTraceEvent[] = []
    let seed = 20
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(firstSession, firstRelay),
      sessionFactory: factory,
      randomBytes: (length) => new Uint8Array(length).fill(seed++),
      offersFactory: () => ({
        offer: async () => { throw new Error('synthetic path-scoped failure') },
      }),
      nativePeerUsable: () => true,
      connectivityTrace: { current: (event) => {
        if (event.eventName === 'peer_attempt') milestones.push(event)
      } },
    })
    const activation = supervisor.beginConnectivity('preview')
    await flushReconciliation()
    const first = milestones.find((milestone) =>
      milestone.stage === 'negotiation-deadline-armed')
    expect(first).toBeDefined()

    firstSession.detach(1)
    await flushReconciliation()
    const armed = milestones.filter((milestone) =>
      milestone.stage === 'negotiation-deadline-armed')
    expect(armed).toHaveLength(2)
    expect(armed[1]?.correlation.protocolSessionId?.copyBytes()).toEqual(
      secondSession.protocolSessionIdentity.copyBytes(),
    )
    expect(armed[1]?.correlation.protocolSessionId?.copyBytes()).not.toEqual(
      armed[0]?.correlation.protocolSessionId?.copyBytes(),
    )
    expect(armed[1]?.correlation.peerPathId?.copyBytes()).not.toEqual(
      armed[0]?.correlation.peerPathId?.copyBytes(),
    )
    expect(armed[1]?.correlation.peerAttemptId?.copyBytes()).not.toEqual(
      armed[0]?.correlation.peerAttemptId?.copyBytes(),
    )
    expect(supervisor.contentLaneCount(activation.routes)).toBe(1)

    activation.close()
    await supervisor.close()
  })

  it('keeps dispatch observations contiguous across fresh protocol generations', async () => {
    const firstSession = new FakeSession([1])
    const firstRelay = new TrackedRelay(1)
    const secondSession = new FakeSession([10])
    const secondRelay = new TrackedRelay(10)
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => core(secondSession, secondRelay)
    const dispatches: BlockDispatchObservation[] = []
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(firstSession, firstRelay),
      sessionFactory: factory,
      randomBytes: (length) => new Uint8Array(length).fill(15),
      onBlockDispatched: (observation) => dispatches.push(observation),
    })
    const download = supervisor.beginConnectivity('download')

    await dispatchOnCurrentGeneration(supervisor, 1, 0n)
    firstSession.detach(1)
    await flushReconciliation()
    expect(supervisor.generationId).toBe(2)
    await dispatchOnCurrentGeneration(supervisor, 10, 1n)

    expect(dispatches.map((observation) => observation.dispatchSequence)).toEqual([1, 2])
    download.close()
    await supervisor.close()
  })

  it('reattaches one relay to the same generation when P2P survives', async () => {
    const session = new FakeSession([1, 2])
    const initialRelay = new TrackedRelay(1)
    const replacementRelay = new TrackedRelay(3)
    const factory = new FakeSessionFactory()
    factory.attachRelayImpl = async (target, signal) => {
      signal.throwIfAborted()
      expect(target).toBe(session as unknown as ReceiverSessionRuntime)
      session.attach(3)
      return { relay: replacementRelay.connection, laneId: 3, laneEpoch: 1 }
    }
    const { supervisor } = supervisorFixture(session, initialRelay, factory)
    const generations: number[] = []
    supervisor.subscribeProtocolGeneration(observation => {
      generations.push(observation.generationId)
    })

    session.detach(1)
    await flushReconciliation()

    expect(factory.attachRelayCalls).toBe(1)
    expect(factory.connectFreshCalls).toBe(0)
    expect(supervisor.generationId).toBe(1)
    expect(session.availableLaneIds()).toEqual([2, 3])
    expect(initialRelay.closeCalls).toBe(1)
    expect(generations).toEqual([])

    await supervisor.close()
  })

  it('singleflights a fresh generation when every lane is lost', async () => {
    const firstSession = new FakeSession([1])
    const firstRelay = new TrackedRelay(1)
    const secondSession = new FakeSession([10])
    const secondRelay = new TrackedRelay(10)
    const fresh = deferred<ProtocolGenerationCore>()
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = () => fresh.promise
    const { supervisor } = supervisorFixture(firstSession, firstRelay, factory)
    const generations: Array<{ generationId: number; protocolSessionIdentity: unknown }> = []
    supervisor.subscribeProtocolGeneration(observation => {
      generations.push({
        generationId: observation.generationId,
        protocolSessionIdentity: observation.protocolSessionIdentity,
      })
    })
    const waiters = [
      supervisor.waitForGenerationAfter(1),
      supervisor.waitForGenerationAfter(1),
      supervisor.waitForGenerationAfter(1),
    ]

    firstSession.detach(1)
    firstSession.detach(1)
    await flushReconciliation()
    expect(factory.connectFreshCalls).toBe(1)
    expect(supervisor.generationId).toBe(1)

    fresh.resolve(core(secondSession, secondRelay))
    await Promise.all(waiters)

    expect(factory.connectFreshCalls).toBe(1)
    expect(factory.attachRelayCalls).toBe(0)
    expect(supervisor.generationId).toBe(2)
    expect(firstSession.closeCalls).toBeGreaterThan(0)
    expect(generations).toEqual([{
      generationId: 2,
      protocolSessionIdentity: secondSession.protocolSessionIdentity,
    }])

    await supervisor.close()
  })

  registerProtocolSessionReplacementWaitTests()

  it('publishes stop before lane cleanup can request another dial', async () => {
    const session = new FakeSession([1, 2])
    const relay = new TrackedRelay(1)
    const { factory, supervisor } = supervisorFixture(session, relay)

    const closing = supervisor.close()
    expect(factory.closeCalls).toBe(1)
    await closing
    session.detach(1)
    await flushReconciliation()

    expect(supervisor.isStopped).toBe(true)
    expect(factory.attachRelayCalls).toBe(0)
    expect(factory.connectFreshCalls).toBe(0)
    expect(factory.closeCalls).toBe(1)
  })

  it('treats a changed ShareInstance during relay recovery as terminal', async () => {
    const session = new FakeSession([1, 2])
    const relay = new TrackedRelay(1)
    const factory = new FakeSessionFactory()
    const stale = new StaleShareInstanceError('stale authenticated share')
    factory.attachRelayImpl = async () => { throw stale }
    const { supervisor } = supervisorFixture(session, relay, factory)
    const terminal = expect(supervisor.waitForGenerationAfter(1)).rejects.toBe(stale)

    session.detach(1)
    await terminal

    expect(factory.attachRelayCalls).toBe(1)
    expect(factory.connectFreshCalls).toBe(0)
    expect(factory.closeCalls).toBe(1)
    expect(supervisor.contentLaneCount(new ConnectivityRouteAuthority())).toBe(0)

    await supervisor.close()
  })

  it('does not redial after an authenticated session failure while another lane survives', async () => {
    const session = new FakeSession([1, 2])
    const relay = new TrackedRelay(1)
    const { factory, supervisor } = supervisorFixture(session, relay)
    const fatal = new SessionRuntimeError('session', 'authenticated envelope failed')
    const terminal = expect(supervisor.waitForGenerationAfter(1)).rejects.toBe(fatal)

    session.detach(1, fatal)
    await terminal
    await flushReconciliation()

    expect(factory.attachRelayCalls).toBe(0)
    expect(factory.connectFreshCalls).toBe(0)
    expect(factory.closeCalls).toBe(1)

    await supervisor.close()
  })

  it('keeps reconnect authority isolated between receivers', async () => {
    const firstSession = new FakeSession([1, 2])
    const secondSession = new FakeSession([1, 2])
    const firstRelay = new TrackedRelay(1)
    const secondRelay = new TrackedRelay(2)
    const firstFactory = new FakeSessionFactory()
    const secondFactory = new FakeSessionFactory()
    firstFactory.attachRelayImpl = async () => {
      firstSession.attach(3)
      return { relay: new TrackedRelay(3).connection, laneId: 3, laneEpoch: 1 }
    }
    const first = supervisorFixture(firstSession, firstRelay, firstFactory, descriptor(1)).supervisor
    const second = supervisorFixture(secondSession, secondRelay, secondFactory, descriptor(20)).supervisor

    firstSession.detach(1)
    await flushReconciliation()

    expect(firstFactory.attachRelayCalls).toBe(1)
    expect(secondFactory.attachRelayCalls).toBe(0)
    expect(first.generationId).toBe(1)
    expect(second.generationId).toBe(1)
    expect(secondSession.availableLaneIds()).toEqual([1, 2])

    await Promise.all([first.close(), second.close()])
  })
})

function registerProtocolSessionReplacementWaitTests(): void {
  it('waits by issuing ProtocolSession identity and resolves immediately when already stale', async () => {
    const firstSession = new FakeSession([1])
    const firstRelay = new TrackedRelay(1)
    const secondSession = new FakeSession([10])
    const secondRelay = new TrackedRelay(10)
    const fresh = deferred<ProtocolGenerationCore>()
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = () => fresh.promise
    const { supervisor } = supervisorFixture(firstSession, firstRelay, factory)
    const replacement = supervisor.waitForProtocolSessionReplacement(
      firstSession.protocolSessionIdentity,
      new AbortController().signal,
    )

    firstSession.detach(1)
    await flushReconciliation()
    fresh.resolve(core(secondSession, secondRelay))
    await replacement
    await expect(supervisor.waitForProtocolSessionReplacement(
      firstSession.protocolSessionIdentity,
      new AbortController().signal,
    )).resolves.toBeUndefined()

    const controller = new AbortController()
    const reason = new DOMException('capacity wait canceled', 'AbortError')
    const canceled = supervisor.waitForProtocolSessionReplacement(
      secondSession.protocolSessionIdentity,
      controller.signal,
    )
    controller.abort(reason)
    await expect(canceled).rejects.toBe(reason)
    await supervisor.close()
  })

  it('does not treat same-generation relay reattachment as ProtocolSession replacement', async () => {
    const session = new FakeSession([1, 2])
    const initialRelay = new TrackedRelay(1)
    const replacementRelay = new TrackedRelay(3)
    const factory = new FakeSessionFactory()
    factory.attachRelayImpl = async () => {
      session.attach(3)
      return { relay: replacementRelay.connection, laneId: 3, laneEpoch: 1 }
    }
    const { supervisor } = supervisorFixture(session, initialRelay, factory)
    const controller = new AbortController()
    let replaced = false
    const waiting = supervisor.waitForProtocolSessionReplacement(
      session.protocolSessionIdentity,
      controller.signal,
    ).then(() => { replaced = true })

    session.detach(1)
    await flushReconciliation()
    expect(supervisor.generationId).toBe(1)
    expect(replaced).toBe(false)
    controller.abort(new DOMException('test completed', 'AbortError'))
    await expect(waiting).rejects.toMatchObject({ name: 'AbortError' })
    await supervisor.close()
  })
}

describe('bounded protocol generation replacement', () => {
  it('keeps generation waiters through a long outage and wakes the same recovery owner', async () => {
    vi.useFakeTimers()
    const session = new FakeSession([1])
    const relay = new TrackedRelay(1)
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => { throw new Error('network unavailable') }
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(), initial: core(session, relay), sessionFactory: factory,
      policy: 'relay-only', clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
    })
    let settled = false
    const waiting = supervisor.waitForGenerationAfter(1).then(() => { settled = true })
    let state: unknown
    supervisor.connection.subscribe(value => { state = value })
    session.detach(1)
    await vi.advanceTimersByTimeAsync(600_000)
    expect(settled).toBe(false)
    expect(factory.connectFreshCalls).toBeLessThanOrEqual(16)
    expect(state).toMatchObject({ kind: 'reconnecting', activity: { kind: 'waiting' } })
    expect(supervisor.generationId).toBe(1)
    expect(session.isClosed).toBe(true)
    const replacement = deferred<ProtocolGenerationCore>()
    let handshakeActive = false
    factory.connectFreshImpl = async () => { handshakeActive = true; return replacement.promise }
    supervisor.requestReconnect()
    await flushReconciliation()
    while (!handshakeActive) await vi.advanceTimersToNextTimerAsync()
    const calls = factory.connectFreshCalls
    supervisor.requestReconnect()
    supervisor.requestReconnect()
    await flushReconciliation()
    expect(factory.connectFreshCalls).toBe(calls)
    replacement.resolve(core(new FakeSession([2]), new TrackedRelay(2)))
    await waiting
    expect(supervisor.generationId).toBe(2)
    expect(factory.closeCalls).toBe(0)
    expect(state).toEqual({ kind: 'connected' })
    await supervisor.close()
  })
})

describe('independent receiver relay set', () => {
  it('admits a fast extra relay while another is pending and reconnects only the failed endpoint', async () => {
    const session = new FakeSession([1])
    const initial = new TrackedRelay(1)
    const second = new TrackedRelay(2)
    const third = new TrackedRelay(3)
    const replacement = new TrackedRelay(4)
    const slow = deferred<AttachedRelay>()
    const factory = new FakeSessionFactory()
    factory.relayBases.push('https://slow.example', 'https://fast.example')
    const requested: string[] = []
    factory.attachRelayImpl = async (_session, _signal, relayBase) => {
      requested.push(relayBase)
      if (relayBase === 'https://slow.example') return slow.promise
      const replacing = requested.filter((base) => base === relayBase).length > 1
      const laneId = replacing ? 4 : 3
      session.attach(laneId)
      return { relay: replacing ? replacement.connection : third.connection, laneId, laneEpoch: 1 }
    }
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(), initial: core(session, initial), sessionFactory: factory, policy: 'relay-only',
    })
    const activation = supervisor.beginConnectivity('download')
    await flushReconciliation()
    expect(requested).toEqual(['https://slow.example', 'https://fast.example'])
    expect(supervisor.contentLaneCount(activation.routes)).toBe(2)
    expect(initial.closeCalls).toBe(0)
    session.attach(2)
    slow.resolve({ relay: second.connection, laneId: 2, laneEpoch: 1 })
    await flushReconciliation()
    expect(supervisor.contentLaneCount(activation.routes)).toBe(3)
    session.detach(3)
    await flushReconciliation()
    expect(supervisor.generationId).toBe(1)
    expect(requested).toEqual(['https://slow.example', 'https://fast.example', 'https://fast.example'])
    expect(supervisor.contentLaneCount(activation.routes)).toBe(3)
    expect(second.closeCalls).toBe(0)
    expect(third.closeCalls).toBe(1)
    activation.close()
    await supervisor.close()
    expect([initial.closeCalls, second.closeCalls, replacement.closeCalls]).toEqual([1, 1, 1])
  })

  it('never admits initial, extra, or reconnected relay content in p2p-only', async () => {
    const session = new FakeSession([1])
    const initial = new TrackedRelay(1)
    const extra = new TrackedRelay(2)
    const replaced = new TrackedRelay(3)
    const factory = new FakeSessionFactory()
    factory.relayBases.push('https://extra.example')
    let calls = 0
    factory.attachRelayImpl = async () => {
      const laneId = ++calls + 1
      session.attach(laneId)
      return { relay: calls === 1 ? extra.connection : replaced.connection, laneId, laneEpoch: 1 }
    }
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(), initial: core(session, initial), sessionFactory: factory,
      policy: 'p2p-only', nativePeerUsable: () => false,
    })
    const observedPathLanes: number[] = []
    supervisor.pathActivity.subscribe(snapshot => observedPathLanes.push(snapshot.lanes.length))
    const activation = supervisor.beginConnectivity('download')
    await flushReconciliation()
    expect(supervisor.contentLaneCount(activation.routes)).toBe(0)
    expect(supervisor.currentGeneration()!.lanes.size).toBe(0)
    session.detach(2)
    await flushReconciliation()
    expect(calls).toBe(2)
    expect(supervisor.contentLaneCount(activation.routes)).toBe(0)
    expect(supervisor.currentGeneration()!.lanes.size).toBe(0)
    expect(observedPathLanes).toEqual([0])
    await expect(supervisor.currentGeneration()!.lanes.requests.run(
      { kind: 'list_children' },
      async ({ laneId }) => laneId,
    )).resolves.toBe(1)
    activation.close()
    await supervisor.close()
  })
})

describe('v2 browser session factory descriptor continuity', () => {
  it('retains endpoint failure identity and disables only STOP across fresh generations', async () => {
    const expected = descriptor(1)
    const relay = new TrackedRelay(4)
    const calls: string[] = []
    const stopped = new RelayReceiverError('stopped', { relayError: {
      code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0,
    } })
    const factory = new BrowserSessionFactory({
      relayBases: ['stopped', 'recoverable'], descriptor: expected,
      capability: { suite: 2, readSecret: identity(1), pkHash: identity(2),
        shareIdRaw: new Uint8Array(12), shareId: 'share' },
      descriptorObject: relay.connection.descriptorObject,
      dialRelay: async (endpoint) => {
        calls.push(endpoint)
        if (endpoint === 'stopped') throw stopped
        if (calls.filter((value) => value === 'recoverable').length === 1) throw new Error('outage')
        return relay.connection
      },
      openDescriptor: async () => expected,
      connectSession: async () => new FakeSession([4]) as unknown as ReceiverSessionRuntime,
    })
    await expect(factory.connectFresh(new AbortController().signal)).rejects.toMatchObject({
      errors: [{ relayIdentity: 'stopped', cause: stopped }, { relayIdentity: 'recoverable', cause: expect.any(Error) }],
    })
    const next = await factory.connectFresh(new AbortController().signal)
    expect(next.relayBase).toBe('recoverable')
    expect(calls).toEqual(['stopped', 'recoverable', 'recoverable'])
    await next.session.close()
    await next.relay.close()
    factory.close()
  })

  it('owns one named relay admission deadline outside the session runtime', async () => {
    vi.useFakeTimers()
    const expected = descriptor(1)
    const relay = new TrackedRelay(4)
    const capability: Suite02CapabilityKey = {
      suite: 2,
      readSecret: new Uint8Array(16).fill(1),
      pkHash: new Uint8Array(16).fill(2),
      shareIdRaw: new Uint8Array(12).fill(3),
      shareId: 'share',
    }
    const signals: AbortSignal[] = []
    const session = {
      requestLaneGrant: async (_laneId: number, options: { readonly signal: AbortSignal }) => {
        signals.push(options.signal)
        return {
          laneId: 9,
          laneEpoch: 1,
          grantOperationId: identity(91),
          attachNonce: identity(92),
        }
      },
      adoptGrantedLane: async (
        _channel: unknown,
        _grant: unknown,
        options: { readonly signal: AbortSignal },
      ) => {
        signals.push(options.signal)
        return Object.freeze({
          disposition: 'accepted' as const,
          installation: 'installed' as const,
          grantOperationId: '',
          laneId: 9,
          laneEpoch: 1,
        })
      },
    } as unknown as ReceiverSessionRuntime
    const factory = new BrowserSessionFactory({
      relayBases: ['https://relay.example'],
      capability,
      descriptor: expected,
      descriptorObject: relay.connection.descriptorObject,
      dialRelay: async () => relay.connection,
      openDescriptor: async () => expected,
    })
    const parent = new AbortController()

    await expect(factory.attachRelay(session, parent.signal, 'https://relay.example')).resolves.toMatchObject({ laneId: 9 })
    expect(signals).toHaveLength(2)
    expect(signals[0]).toBe(signals[1])
    expect(signals[0]).not.toBe(parent.signal)
    expect(signals[0]?.aborted).toBe(false)
    expect(vi.getTimerCount()).toBe(0)
    factory.close()
  })

  it('closes an equivocated relay before session construction', async () => {
    const expected = descriptor(1)
    const stale = descriptor(30)
    const relay = new TrackedRelay(4)
    let connectCalls = 0
    const capability: Suite02CapabilityKey = {
      suite: 2,
      readSecret: new Uint8Array(16).fill(1),
      pkHash: new Uint8Array(16).fill(2),
      shareIdRaw: new Uint8Array(12).fill(3),
      shareId: 'share',
    }
    const factory = new BrowserSessionFactory({
      relayBases: ['https://relay.example'],
      capability,
      descriptor: expected,
      descriptorObject: relay.connection.descriptorObject,
      dialRelay: async () => relay.connection,
      openDescriptor: async () => stale,
      connectSession: async () => {
        connectCalls += 1
        return {} as ReceiverSessionRuntime
      },
    })

    await expect(factory.connectFresh(new AbortController().signal))
      .rejects.toMatchObject({ cause: expect.any(StaleShareInstanceError) })
    expect(relay.closeCalls).toBe(1)
    expect(connectCalls).toBe(0)

    factory.close()
  })

  it('pins the byte-exact authenticated descriptor object across relay redials', async () => {
    const expected = descriptor(1)
    const relay = new TrackedRelay(4)
    const capability: Suite02CapabilityKey = {
      suite: 2,
      readSecret: new Uint8Array(16).fill(1),
      pkHash: new Uint8Array(16).fill(2),
      shareIdRaw: new Uint8Array(12).fill(3),
      shareId: 'share',
    }
    const factory = new BrowserSessionFactory({
      relayBases: ['https://relay.example'],
      capability,
      descriptor: expected,
      descriptorObject: Uint8Array.of(99),
      dialRelay: async () => relay.connection,
      openDescriptor: async () => expected,
      connectSession: async () => {
        throw new Error('Equivocated descriptor bytes must fail before session construction')
      },
    })

    await expect(factory.connectFresh(new AbortController().signal))
      .rejects.toMatchObject({ cause: expect.objectContaining({ message: expect.stringContaining('authenticated descriptor object') }) })
    expect(relay.closeCalls).toBe(1)

    factory.close()
  })
})

it.each(['all-stopped', 'descriptor-conflict'])('ends fresh recovery for %s authority', async (reason) => {
  const session = new FakeSession([1])
  const factory = new FakeSessionFactory()
  const stopped = new RelayReceiverError('stopped', { relayError: {
    code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0,
  } })
  const recovery = new RelayRecovery(['first', 'second'])
  factory.connectFreshImpl = signal => recovery.race(signal, async base => {
    if (reason === 'all-stopped') throw stopped
    if (base === 'first') throw new StaleShareInstanceError('descriptor conflict')
    throw new Error('outage')
  }, async () => undefined)
  const supervisor = new ReceiverReconnectSupervisor({
    descriptor: descriptor(), initial: core(session, new TrackedRelay(1)), sessionFactory: factory,
    policy: 'relay-only', clock: { now: () => 0, sleep: async () => undefined },
  })
  const connections: string[] = []
  supervisor.connection.subscribe(snapshot => connections.push(snapshot.kind))
  const outcome = supervisor.waitForGenerationAfter(1).then(() => 'recovered', () => 'terminal')
  session.detach(1)
  expect(await outcome).toBe('terminal')
  expect(connections).toEqual(['connected', 'reconnecting', 'ended'])
  expect(factory.connectFreshCalls).toBe(1)
  await supervisor.close()
})

it('one stopped relay must not prevent generation recovery through another endpoint', async () => {
  const session = new FakeSession([1])
  const next = new FakeSession([2])
  const relay = new TrackedRelay(1)
  const factory = new FakeSessionFactory()
  factory.connectFreshImpl = async () => {
    if (factory.connectFreshCalls === 1) throw new AggregateError([
      new RelayReceiverError('endpoint A stopped', { relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 } }),
      new Error('endpoint B temporarily offline'),
    ])
    return core(next, new TrackedRelay(2))
  }
  const supervisor = new ReceiverReconnectSupervisor({
    descriptor: descriptor(), initial: core(session, relay), sessionFactory: factory,
    policy: 'relay-only', clock: { now: () => 0, sleep: async () => undefined },
  })
  const outcome = supervisor.waitForGenerationAfter(1).then(() => 'recovered', () => 'terminal')
  session.detach(1)
  const result = await outcome
  await supervisor.close()
  expect(result).toBe('recovered')
})

describe('wake detection and stalled-lane recovery loop', () => {
  it('classifies online, sleep clock drift, and ordinary tab visibility transitions cleanly', () => {
    const windowTarget = new EventTarget()
    const documentTarget = Object.assign(new EventTarget(), {
      visibilityState: 'visible' as DocumentVisibilityState,
    })
    let wall = 100_000
    let mono = 1_000
    const wakes: string[] = []
    const monitor = new SystemWakeMonitor({
      onWake: kind => wakes.push(kind),
      windowTarget,
      documentTarget,
      wallNow: () => wall,
      monoNow: () => mono,
    })

    // Ordinary tab switch (wall and monotonic advance together) -> advisory 'visible'.
    documentTarget.visibilityState = 'hidden'
    documentTarget.dispatchEvent(new Event('visibilitychange'))
    wall += 30_000
    mono += 30_000
    documentTarget.visibilityState = 'visible'
    documentTarget.dispatchEvent(new Event('visibilitychange'))

    // OS sleep where monotonic pauses while wall clock jumps -> 'clock-jump'.
    documentTarget.visibilityState = 'hidden'
    documentTarget.dispatchEvent(new Event('visibilitychange'))
    wall += 60_000
    mono += 500
    documentTarget.visibilityState = 'visible'
    documentTarget.dispatchEvent(new Event('visibilitychange'))

    windowTarget.dispatchEvent(new Event('online'))
    monitor.close()
    windowTarget.dispatchEvent(new Event('online'))

    expect(wakes).toEqual(['visible', 'clock-jump', 'online'])
  })

  it('retires a stalled attached lane on BlockInactivityTimeoutError and replaces the generation', async () => {
    const firstSession = new FakeSession([1])
    const secondSession = new FakeSession([10])
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => core(secondSession, new TrackedRelay(10))
    const { supervisor } = supervisorFixture(firstSession, new TrackedRelay(1), factory)
    const activation = supervisor.beginConnectivity('download')

    let stalledGeneration = supervisor.currentGeneration()!
    expect(stalledGeneration.lanes.size).toBe(1)

    const stall = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0, { lane: { laneId: 1, laneEpoch: 0 } }),
    ])
    const recovered = await supervisor.recover(stalledGeneration, activation.routes, stall, undefined)
    expect(recovered).toBe(true)
    expect(supervisor.generationId).toBe(2)
    expect(factory.connectFreshCalls).toBe(1)
    stalledGeneration = supervisor.currentGeneration()!
    expect(stalledGeneration.id).toBe(2)

    activation.close()
    await supervisor.close()
  })

  it('retires only the stalled lane when another healthy lane remains attached', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const { supervisor } = supervisorFixture(session, new TrackedRelay(1), factory)
    const activation = supervisor.beginConnectivity('download')
    session.attach(7)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))

    const current = supervisor.currentGeneration()!
    expect(current.lanes.laneIds()).toEqual([1, 7])

    const stall = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 7, laneEpoch: 1 } }),
    ])
    const recovered = await supervisor.recover(current, activation.routes, stall, undefined)
    expect(recovered).toBe(true)
    expect(supervisor.generationId).toBe(1)
    expect(factory.connectFreshCalls).toBe(0)
    expect(current.lanes.laneIds()).toEqual([1])

    activation.close()
    await supervisor.close()
  })

  it('ignores a delayed inactivity timeout from an earlier epoch after a lane slot is reused and still permits retry', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const traceEvents: unknown[] = []
    const { supervisor } = supervisorFixture(
      session, new TrackedRelay(1), factory, descriptor(), undefined,
      { current: event => { if (event.eventName === 'connection_recovery') traceEvents.push(event) } },
    )
    const activation = supervisor.beginConnectivity('download')
    expect(session.attach(7)).toBe(1)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))
    session.detach(7)
    expect(session.attach(7)).toBe(2)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))

    const current = supervisor.currentGeneration()!
    expect(current.lanes.laneIds()).toEqual([1, 7])
    expect(current.lanes.laneEpoch(7)).toBe(2)

    const staleTimeout = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 7, laneEpoch: 1 } }),
    ])
    const recovered = await supervisor.recover(current, activation.routes, staleTimeout, undefined)
    expect(recovered).toBe(true)
    expect(supervisor.generationId).toBe(1)
    expect(current.lanes.laneIds()).toEqual([1, 7])
    expect(current.lanes.laneEpoch(7)).toBe(2)
    expect(session.laneEpoch(7)).toBe(2)
    expect(traceEvents).toEqual([])

    activation.close()
    await supervisor.close()
  })

  it('retires only the still-live stalled lane when an error mixes a superseded epoch with an active stalled lane', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const { supervisor } = supervisorFixture(session, new TrackedRelay(1), factory)
    const activation = supervisor.beginConnectivity('download')
    expect(session.attach(7)).toBe(1)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))
    session.detach(7)
    expect(session.attach(7)).toBe(2)
    await supervisor.execute(undefined, async generation => generation.connectivity.addRelayLane(7))

    const current = supervisor.currentGeneration()!
    const mixed = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0, { lane: { laneId: 7, laneEpoch: 1 } }),
      new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 1, laneEpoch: 0 } }),
    ])
    const recovered = await supervisor.recover(current, activation.routes, mixed, undefined)
    expect(recovered).toBe(true)
    expect(supervisor.generationId).toBe(1)
    expect(current.lanes.laneIds()).toEqual([7])
    expect(current.lanes.laneEpoch(7)).toBe(2)

    activation.close()
    await supervisor.close()
  })

  it('falls back to retiring currently admitted lanes only when an inactivity timeout has no lane attribution', async () => {
    const firstSession = new FakeSession([1])
    const secondSession = new FakeSession([10])
    const factory = new FakeSessionFactory()
    factory.connectFreshImpl = async () => core(secondSession, new TrackedRelay(10))
    const { supervisor } = supervisorFixture(firstSession, new TrackedRelay(1), factory)
    const activation = supervisor.beginConnectivity('download')

    const stalledGeneration = supervisor.currentGeneration()!
    const unattributed = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0),
    ])
    expect(await supervisor.recover(stalledGeneration, activation.routes, unattributed, undefined)).toBe(true)
    expect(supervisor.generationId).toBe(2)
    expect(factory.connectFreshCalls).toBe(1)

    activation.close()
    await supervisor.close()
  })

  it('awaits direct-lane replacement on non-timeout churn in p2p-only without admitting relay', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(session, new TrackedRelay(1)),
      sessionFactory: factory,
      policy: 'p2p-only',
      nativePeerUsable: () => true,
      offersFactory: () => ({
        offer: (_route, signal) => new Promise((_resolve, reject) => {
          signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        }),
      }),
    })
    const pathSnapshots: number[] = []
    supervisor.pathActivity.subscribe(snapshot => pathSnapshots.push(snapshot.lanes.length))
    const activation = supervisor.beginConnectivity('download')
    const current = supervisor.currentGeneration()!
    expect(pathSnapshots).toEqual([0])
    expect(current.lanes.size).toBe(0)
    expect(current.lanes.eligibleSize(activation.routes)).toBe(0)

    let settled = false
    const churn = new BlockLaneAttemptsError([new SessionRuntimeError('lane', 'direct lane detached')])
    const recovery = supervisor.recover(current, activation.routes, churn, undefined).then(result => {
      settled = true
      return result
    })
    await flushReconciliation()
    expect(settled).toBe(false)

    current.lanes.add(new ImmediateBlockLane(2), 'direct', 1)
    await expect(recovery).resolves.toBe(true)
    expect(supervisor.generationId).toBe(1)
    expect(session.availableLaneIds()).toEqual([1])

    activation.close()
    await supervisor.close()
  })

  it('rejects awaiting p2p-only lane recovery with the route authority error when direct paths fail', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const failOffer = deferred<void>()
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(session, new TrackedRelay(1)),
      sessionFactory: factory,
      policy: 'p2p-only',
      nativePeerUsable: () => true,
      offersFactory: () => ({
        offer: async () => {
          await failOffer.promise
          throw new CandidateLimitExceededError(64)
        },
      }),
    })
    const activation = supervisor.beginConnectivity('download')
    const current = supervisor.currentGeneration()!
    const churn = new BlockLaneAttemptsError([new SessionRuntimeError('lane', 'direct lane detached')])
    const recovery = supervisor.recover(current, activation.routes, churn, undefined)
    await flushReconciliation()

    failOffer.resolve()
    await expect(recovery).rejects.toThrow('No authenticated direct path is available')
    expect(activation.routes.active).toBe(false)

    activation.close()
    await supervisor.close()
  })

  it('keeps the signaling relay lane alive on an unattributed inactivity timeout in p2p-only', async () => {
    const session = new FakeSession([1])
    const factory = new FakeSessionFactory()
    const supervisor = new ReceiverReconnectSupervisor({
      descriptor: descriptor(),
      initial: core(session, new TrackedRelay(1)),
      sessionFactory: factory,
      policy: 'p2p-only',
      nativePeerUsable: () => true,
      offersFactory: () => ({
        offer: (_route, signal) => new Promise((_resolve, reject) => {
          signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        }),
      }),
    })
    const activation = supervisor.beginConnectivity('download')
    const current = supervisor.currentGeneration()!
    const directEpoch = session.attach(2)
    current.lanes.add(new ImmediateBlockLane(2), 'direct', directEpoch)

    let settled = false
    const unattributed = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0),
    ])
    const recovery = supervisor.recover(current, activation.routes, unattributed, undefined).then(result => {
      settled = true
      return result
    })
    await flushReconciliation()
    expect(settled).toBe(false)
    expect(supervisor.generationId).toBe(1)
    expect(factory.connectFreshCalls).toBe(0)
    expect(session.availableLaneIds()).toEqual([1])
    expect(current.lanes.laneIds()).toEqual([])

    current.lanes.add(new ImmediateBlockLane(3), 'direct', 1)
    await expect(recovery).resolves.toBe(true)

    activation.close()
    await supervisor.close()
  })
})
