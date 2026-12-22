import { describe, expect, it } from 'vitest'
import { defaultICEEndpointPool } from '../../src/connectivity/ice-policy/defaults'
import { LANE_REJECT } from '../../src/session/lane-codec'
import { PeerSlotPool } from '../../src/session/peer-slots/slots'
import { PeerAttemptBudget } from '../../src/connectivity/peer-set/budget'
import { PeerNetworkGeneration } from '../../src/connectivity/peer-set/network-generation'
import { PeerPathControl } from '../../src/connectivity/peer-set/path-control'
import {
  BROWSER_REARM_DEBOUNCE_MILLISECONDS,
  BrowserPeerRecoveryRearmSource,
  MINIMUM_REARM_DELAY_MILLISECONDS,
  type BrowserNetworkConnection,
} from '../../src/connectivity/peer-set/rearm'
import { encodePeerPathControl, PEER_PATH_CONTROL_KIND } from '../../src/protocol/peer-path-control'
import type { ReceiverSessionRuntime } from '../../src/session/runtime'
import type { PeerRecoveryTraceEvent } from '../../src/connectivity/diagnostics'
import {
  createPeerAttemptIdentity,
  createPeerPathIdentityValue,
  createProtocolSessionIdentity,
} from '../../src/session/identities'
import type { PeerAttemptCancellationOwner, PeerAttemptResult } from '../../src/connectivity/peer-failure'
import {
  PeerRecoverySupervisor,
  createPeerRecoveryPolicy,
  type PeerAttemptContext,
  type PeerAttemptHandle,
  type PeerRecoveryAttemptFactory,
  type PeerRecoveryClock,
  type PeerRecoveryState,
  type PeerRecoverySupervisorOptions,
} from '../../src/connectivity/peer-set/path'

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

const SESSION_ID = createProtocolSessionIdentity(identity(1))
const PEER_PATH_ID = createPeerPathIdentityValue(identity(2))

const TRANSIENT: PeerAttemptResult = Object.freeze({
  type: 'failed',
  failure: Object.freeze({
    kind: 'local-transient',
    phase: 'negotiation',
    reason: 'transport-loss',
  }),
})

function admitted(laneId = 7, laneEpoch = 1): PeerAttemptResult {
  return Object.freeze({
    type: 'admitted',
    lane: Object.freeze({ laneId, laneEpoch }),
  })
}

function admissionLimited(retryAfterMilliseconds: number): PeerAttemptResult {
  return Object.freeze({
    type: 'failed',
    failure: Object.freeze({
      kind: 'authenticated-lane-rejection',
      rejection: Object.freeze({
        code: LANE_REJECT.admissionLimited,
        retryAfterMilliseconds,
      }),
    }),
  })
}

class ManualClock implements PeerRecoveryClock {
  #now = 0
  readonly sleeps: { readonly at: number; readonly ms: number }[] = []
  readonly #pending = new Set<{
    readonly deadline: number
    readonly resolve: () => void
    readonly reject: (reason: unknown) => void
    readonly signal: AbortSignal
    readonly aborted: () => void
  }>()

  get activeTimers(): number {
    return this.#pending.size
  }

  now(): number {
    return this.#now
  }

  sleep(milliseconds: number, signal: AbortSignal): Promise<void> {
    this.sleeps.push({ at: this.#now, ms: milliseconds })
    if (signal.aborted) return Promise.reject(signal.reason)
    if (milliseconds === 0) return Promise.resolve()
    return new Promise<void>((resolve, reject) => {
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

class FakeEventTarget implements Pick<EventTarget, 'addEventListener' | 'removeEventListener'> {
  readonly #listeners = new Map<string, Set<EventListenerOrEventListenerObject>>()

  addEventListener(type: string, listener: EventListenerOrEventListenerObject | null): void {
    if (listener === null) return
    let set = this.#listeners.get(type)
    if (set === undefined) {
      set = new Set()
      this.#listeners.set(type, set)
    }
    set.add(listener)
  }

  removeEventListener(type: string, listener: EventListenerOrEventListenerObject | null): void {
    if (listener === null) return
    this.#listeners.get(type)?.delete(listener)
  }

  emit(type: string): void {
    for (const listener of [...(this.#listeners.get(type) ?? [])]) {
      if (typeof listener === 'function') listener(new Event(type))
      else listener.handleEvent(new Event(type))
    }
  }

  listenerCount(type: string): number {
    return this.#listeners.get(type)?.size ?? 0
  }
}

class FakeNetworkConnection extends FakeEventTarget implements BrowserNetworkConnection {
  type?: string
  effectiveType?: string
  rtt?: number
  downlink?: number

  constructor(initial: {
    readonly type?: string
    readonly effectiveType?: string
    readonly rtt?: number
    readonly downlink?: number
  } = {}) {
    super()
    if (initial.type !== undefined) this.type = initial.type
    if (initial.effectiveType !== undefined) this.effectiveType = initial.effectiveType
    if (initial.rtt !== undefined) this.rtt = initial.rtt
    if (initial.downlink !== undefined) this.downlink = initial.downlink
  }
}

type AttemptScript = PeerAttemptResult | 'pending'

class ScriptedAttempts implements PeerRecoveryAttemptFactory {
  readonly contexts: PeerAttemptContext[] = []
  readonly cancellations: PeerAttemptCancellationOwner[] = []
  readonly #script: AttemptScript[]
  readonly #pending = new Map<number, (result: PeerAttemptResult) => void>()

  constructor(script: AttemptScript[]) {
    this.#script = [...script]
  }

  createAttempt(context: PeerAttemptContext): PeerAttemptHandle {
    const index = this.contexts.length
    this.contexts.push(context)
    const scripted = this.#script[index] ?? 'pending'
    const result = scripted === 'pending'
      ? new Promise<PeerAttemptResult>((resolve) => this.#pending.set(index, resolve))
      : Promise.resolve(scripted)
    return {
      attemptId: createPeerAttemptIdentity(identity(index + 3)),
      result,
      cancel: (owner) => {
        this.cancellations.push(owner)
        this.#pending.get(index)?.(Object.freeze({ type: 'lifecycle-cancelled', owner }))
        this.#pending.delete(index)
      },
    }
  }

  settle(index: number, result: PeerAttemptResult): void {
    const resolve = this.#pending.get(index)
    if (resolve === undefined) throw new Error('attempt is not pending')
    this.#pending.delete(index)
    resolve(result)
  }
}

function fixture(
  script: AttemptScript[],
  overrides: Partial<PeerRecoverySupervisorOptions> = {},
) {
  const attempts = new ScriptedAttempts(script)
  const clock = overrides.clock instanceof ManualClock ? overrides.clock : new ManualClock()
  const events: PeerRecoveryTraceEvent[] = []
  return {
    attempts,
    clock,
    events,
    supervisor: new PeerRecoverySupervisor({
      slot: new PeerSlotPool().acquire(),
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      attempts,
      clock,
      random: () => 0,
      trace: { current: (event) => {
        if (event.eventName === 'peer_recovery') events.push(event)
      } },
      ...overrides,
    }),
  }
}

async function turn(): Promise<void> {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}

describe('network-change wave rearm', () => {
  it('rearms a quiescent wave on remote network-changed without letting late mapping-ready renew it', async () => {
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
    const { supervisor, attempts, events } = fixture([TRANSIENT, admitted()], { policy })
    const activation = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    supervisor.pathChanged('mapping-ready')
    await turn()
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('quiescent')

    // A same-millisecond network-changed notice is not suppressed by the preceding mapping-ready.
    supervisor.pathChanged('network-changed')
    await turn()
    await supervisor.join()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    expect(events).toContainEqual(expect.objectContaining({
      stage: 'wave-rearmed',
      waveOrdinal: 2,
      trigger: 'network-change',
    }))
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })

  it('delivers authenticated PeerPathControl network-changed notices to rearm a quiescent supervisor', async () => {
    let receive: ((body: Uint8Array<ArrayBuffer>) => void) | undefined
    const session = {
      subscribePeerPathControls(listener: typeof receive) {
        receive = listener
        return () => { receive = undefined }
      },
      async sendPeerPathControl() { return undefined },
    } as unknown as ReceiverSessionRuntime
    const network = new PeerNetworkGeneration()
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
    const { supervisor, attempts, clock } = fixture([TRANSIENT, admitted()], { policy, network })
    const control = new PeerPathControl(
      session,
      PEER_PATH_ID.copyBytes(),
      network,
      clock,
      (notice) => supervisor.pathChanged(notice),
    )

    control.activate()
    const activation = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    const sendRemote = (sequence: bigint, kind: number) => receive?.(encodePeerPathControl({
      peerPathId: PEER_PATH_ID.copyBytes(),
      networkGenerationId: network.copyBytes(),
      controlSequence: sequence,
      kind,
      validForMilliseconds: 10_000,
      holdForMilliseconds: 0,
    }))

    sendRemote(1n, PEER_PATH_CONTROL_KIND.mappingReady)
    await turn()
    expect(attempts.contexts).toHaveLength(1)

    // Same-tick authenticated networkChanged wakes the quiescent supervisor via PeerPathControl.
    sendRemote(2n, PEER_PATH_CONTROL_KIND.networkChanged)
    await turn()
    await supervisor.join()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    expect(supervisor.state.kind).toBe('admitted')

    control.deactivate()
    activation.close()
    await control.close()
    await supervisor.close()
  })

  it('rearms immediately after the final attempt fails without creating a transient 30s timer', async () => {
    for (const source of ['remote', 'local'] as const) {
      const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
      const { supervisor, attempts, clock, events } = fixture(['pending', admitted()], { policy })
      const activation = supervisor.activate()
      await turn()
      expect(attempts.contexts).toHaveLength(1)

      if (source === 'remote') supervisor.pathChanged('network-changed')
      else supervisor.networkChanged()
      expect(attempts.cancellations).toEqual([])

      attempts.settle(0, TRANSIENT)
      await turn()
      await supervisor.join()

      expect(attempts.cancellations).toEqual([])
      expect(clock.sleeps.some((sleep) => sleep.ms === MINIMUM_REARM_DELAY_MILLISECONDS)).toBe(false)
      expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
        .toEqual([[1, 1], [2, 1]])
      expect(events).toContainEqual(expect.objectContaining({
        stage: 'wave-rearmed',
        waveOrdinal: 2,
        trigger: 'network-change',
      }))
      expect(supervisor.state.kind).toBe('admitted')
      activation.close()
      await supervisor.close()
    }
  })

  it('consumes a mid-wave network change when a subsequent attempt in the same wave already runs', async () => {
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 2,
      sessionMaxAttempts: 4,
      retryInitialBackoffMilliseconds: 10,
      retryBackoffMaximumMilliseconds: 10,
      retryJitterMinimumFactor: 1,
      retryJitterMaximumFactor: 1,
    })
    const { supervisor, attempts, clock } = fixture(['pending', TRANSIENT, admitted()], { policy })
    const activation = supervisor.activate()
    await turn()

    supervisor.pathChanged('network-changed')
    attempts.settle(0, TRANSIENT)
    await turn()
    await clock.advance(10)
    await supervisor.join()

    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [1, 2]])
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })
    activation.close()
    await supervisor.close()
  })

  it('aborts the quiescent rearm timer once a network change starts a new wave', async () => {
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
    const { supervisor, clock } = fixture([TRANSIENT, admitted()], { policy })
    const activation = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('quiescent')
    expect(clock.activeTimers).toBe(1)

    supervisor.pathChanged('network-changed')
    await turn()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('admitted')
    expect(clock.activeTimers).toBe(0)
    activation.close()
    await supervisor.close()
  })

  it('keeps the refill timer intact on network-changed and duplicate activate while budget is exhausted', async () => {
    let unavailable = 0
    const budget = new PeerAttemptBudget(1, 360_000, 60_000)
    expect(budget.takeAttempt(0)).toBe(true)
    const { supervisor, attempts, clock, events } = fixture([admitted()], {
      budget,
      onUnavailable: () => { unavailable += 1 },
    })
    const first = supervisor.activate()
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })
    expect(unavailable).toBe(1)
    expect(events.filter((event) => event.stage === 'session-budget-exhausted')).toHaveLength(1)

    // Advance to 10s before refill (< 30s minimum rearm delay); neither network-changed
    // nor a concurrent activation may postpone the already-approaching refill deadline.
    await clock.advance(50_000)
    supervisor.pathChanged('network-changed')
    const second = supervisor.activate()
    await turn()
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })
    expect(attempts.contexts).toHaveLength(0)

    await clock.advance(10_000)
    await turn()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('admitted')
    first.close()
    second.close()
    await supervisor.close()
  })

  it('schedules post-wave refill after wave release and protects quiescent refill timers from network-changed', async () => {
    let unavailable = 0
    // 130s elapsed capacity refills 1ms per 3ms (390s full refill). After a 100s wave,
    // unused 20s reservation is returned leaving 63.33s, so 85s opportunity refills in 65s.
    const budget = new PeerAttemptBudget(8, 130_000, 390_000)
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 1,
      waveElapsedBudgetMilliseconds: 120_000,
      sessionActiveElapsedBudgetMilliseconds: 130_000,
    })
    const { supervisor, attempts, clock, events } = fixture(['pending', admitted()], {
      budget,
      policy,
      onUnavailable: () => { unavailable += 1 },
    })
    const activation = supervisor.activate()
    await turn()
    await clock.advance(100_000)
    attempts.settle(0, TRANSIENT)
    await supervisor.join()

    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })
    expect(clock.sleeps.at(-1)).toEqual({ at: 100_000, ms: 65_000 })
    expect(unavailable).toBe(1)

    // At 10s before refill, network-changed must not emit duplicate exhaustion or postpone refill.
    await clock.advance(55_000)
    supervisor.pathChanged('network-changed')
    await turn()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })
    expect(unavailable).toBe(1)
    expect(events.filter((event) => event.stage === 'session-budget-exhausted')).toHaveLength(0)

    await clock.advance(10_000)
    await turn()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })

  it('rearms symmetrically when a wave exits session-exhausted but shared budget is available at completion', async () => {
    // 200s elapsed capacity; a sibling holds 110s so Wave 1 can reserve only 90s (< 120s wave).
    // When Wave 1's attempt fails at 88s with a 5s retry delay, delay > remaining.session (2s)
    // exits with session-exhausted. Meanwhile the sibling releases its 110s reservation, so at
    // waveFinished the shared budget has > 85s available and the pending network rearm must run.
    const budget = new PeerAttemptBudget(8, 200_000, 600_000)
    const siblingReservation = budget.reserveElapsed(0, 110_000)
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 3,
      waveElapsedBudgetMilliseconds: 120_000,
      sessionActiveElapsedBudgetMilliseconds: 200_000,
      retryInitialBackoffMilliseconds: 5_000,
      retryBackoffMaximumMilliseconds: 5_000,
      retryJitterMinimumFactor: 1,
      retryJitterMaximumFactor: 1,
    })
    const { supervisor, attempts, clock } = fixture(['pending', admitted()], { budget, policy })
    const activation = supervisor.activate()
    await turn()

    await clock.advance(10_000)
    siblingReservation.release(0, clock.now())
    supervisor.pathChanged('network-changed')

    await clock.advance(78_000)
    attempts.settle(0, TRANSIENT)
    await turn()
    await supervisor.join()

    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })
})

describe('detachment and admission lifecycle races', () => {
  it('retires the previous exhausted-wave cooldown anchor once a direct lane is admitted', async () => {
    const budget = new PeerAttemptBudget(2, 360_000, 20_000)
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 2 })
    const { supervisor, attempts, clock } = fixture([TRANSIENT, admitted(7, 1), admitted(9, 2)], {
      budget,
      policy,
    })
    const activation = supervisor.activate()
    await clock.advance(5_000)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    // Wave 2 is rearmed by a network change and succeeds at T=6_000.
    await clock.advance(1_000)
    supervisor.pathChanged('network-changed')
    await turn()
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 7, laneEpoch: 1 } })

    // Spend the remaining attempt token so detachment at T=10_000 needs 4s of refill (T=14_000).
    // Because Wave 2 succeeded, Wave 1's old T=5_000 anchor must not push recovery to T=35_000.
    await clock.advance(4_000)
    expect(budget.takeAttempt(clock.now())).toBe(true)
    const expectedRefillDelay = budget.nextAttemptDelay(clock.now(), 85_000)
    expect(expectedRefillDelay).toBeGreaterThan(0)
    expect(expectedRefillDelay).toBeLessThan(MINIMUM_REARM_DELAY_MILLISECONDS)

    expect(supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 1,
    })).toBe(true)
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })

    await clock.advance(expectedRefillDelay)
    await turn()
    await supervisor.join()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1], [3, 1]])
    expect(supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
    activation.close()
    await supervisor.close()
  })

  it('recovers when peerDetached races the microtask gap between admission and wave completion', async () => {
    for (const mode of ['sync-observer', 'queued-microtask'] as const) {
      let detachResult: boolean | undefined
      const holder: { supervisor?: PeerRecoverySupervisor } = {}
      const overrides: Partial<PeerRecoverySupervisorOptions> = mode === 'sync-observer'
        ? {
            observeState: (state) => {
              if (state.kind === 'admitted' && state.lane.laneId === 7) {
                detachResult = holder.supervisor?.peerDetached({
                  protocolSessionId: SESSION_ID,
                  peerPathId: PEER_PATH_ID,
                  laneId: 7,
                  laneEpoch: 1,
                })
              }
            },
          }
        : {}
      const { supervisor, attempts } = fixture(['pending', admitted(9, 2)], overrides)
      holder.supervisor = supervisor
      const activation = supervisor.activate()
      await turn()
      attempts.settle(0, admitted(7, 1))

      if (mode === 'queued-microtask') {
        for (let hop = 0; hop < 20 && supervisor.state.kind !== 'admitted'; hop += 1) {
          await Promise.resolve()
        }
        detachResult = supervisor.peerDetached({
          protocolSessionId: SESSION_ID,
          peerPathId: PEER_PATH_ID,
          laneId: 7,
          laneEpoch: 1,
        })
      }

      await turn()
      await supervisor.join()
      expect(detachResult).toBe(true)
      expect(attempts.contexts).toHaveLength(2)
      expect(supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
      activation.close()
      await supervisor.close()
    }
  })

  it('avoids spurious idle transitions on live detachment and avoids phantom pending waves on concurrent activate', async () => {
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 4 })
    const states: PeerRecoveryState['kind'][] = []
    const { supervisor, attempts } = fixture([admitted(7, 1), TRANSIENT, admitted(9, 2)], {
      policy,
      observeState: (state) => states.push(state.kind),
    })

    // Duplicate synchronous activations must not enqueue a second wave behind Wave 1.
    const first = supervisor.activate()
    const second = supervisor.activate()
    expect(supervisor.state.kind).toBe('attempting')
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 7, laneEpoch: 1 } })

    states.length = 0
    expect(supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 1,
    })).toBe(true)
    const third = supervisor.activate()
    await supervisor.join()

    // Live detachment goes directly admitted -> attempting (no spurious 'idle'), and the
    // same-tick activation does not chain an extra Wave 3 after Wave 2 quiesces.
    expect(states).toEqual(['attempting', 'quiescent'])
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])

    first.close()
    second.close()
    third.close()
    await supervisor.close()
  })

  it('keeps remote and local network notices independent without suppressing later local transitions', async () => {
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 4 })
    const { supervisor, attempts, clock } = fixture(['pending', 'pending', admitted()], { policy })
    const activation = supervisor.activate()
    await turn()

    await clock.advance(40_000)
    attempts.settle(0, TRANSIENT)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    // Remote network-changed starts Wave 2; a same-tick local networkChanged is an
    // independent source and still arms Wave 3 when Wave 2 fails.
    supervisor.pathChanged('network-changed')
    await turn()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    supervisor.networkChanged()

    attempts.settle(1, TRANSIENT)
    await turn()
    await supervisor.join()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1], [3, 1]])
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })

  it('never rearms a single-shot throughput path and preserves one-wave p2p-only termination', async () => {
    const sharedNetwork = new PeerNetworkGeneration()
    const initialGeneration = sharedNetwork.id
    let rearmSubscriptions = 0
    const throughput = fixture([TRANSIENT, admitted()], {
      purpose: 'throughput',
      network: sharedNetwork,
      rearmSource: {
        subscribe: () => {
          rearmSubscriptions += 1
          return () => undefined
        },
      },
    })
    const throughputActivation = throughput.supervisor.activate()
    await throughput.supervisor.join()
    throughput.supervisor.pathChanged('network-changed')
    throughput.supervisor.networkChanged()
    await turn()
    expect(rearmSubscriptions).toBe(0)
    expect(sharedNetwork.id).toBe(initialGeneration)
    expect(throughput.attempts.contexts).toHaveLength(1)
    expect(throughput.supervisor.state.kind).toBe('quiescent')
    expect(throughput.clock.activeTimers).toBe(0)
    throughputActivation.close()
    await throughput.supervisor.close()

    // In p2p-only mode, onUnavailable closes the activation before waveFinished can rearm.
    const closer: { close?: () => void } = {}
    const p2pOnly = fixture(['pending', admitted()], {
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 }),
      onUnavailable: () => closer.close?.(),
    })
    const p2pOnlyActivation = p2pOnly.supervisor.activate()
    closer.close = () => p2pOnlyActivation.close()
    await turn()
    p2pOnly.supervisor.pathChanged('network-changed')
    p2pOnly.attempts.settle(0, TRANSIENT)
    await turn()
    await p2pOnly.supervisor.join()
    expect(p2pOnly.attempts.contexts).toHaveLength(1)
    expect(p2pOnly.clock.activeTimers).toBe(0)
    await p2pOnly.supervisor.close()
  })

  it('starts the next wave when activate runs in observeState or same-turn microtasks after returning to idle', async () => {
    for (const scenario of ['browse-ended', 'owner-cancelled', 'browse-detached', 'browse-sync-detached'] as const) {
      for (const mode of ['sync-observer', 'queued-microtask'] as const) {
        let contentActivation: { close(): void } | undefined
        const holder: { supervisor?: PeerRecoverySupervisor } = {}
        let sawIdle = false
        let triggered = false
        const { supervisor, attempts } = fixture(['pending', admitted(9, 2)], {
          observeState: (state) => {
            if (scenario === 'browse-detached' && state.kind === 'admitted' && state.lane.laneId === 7) {
              holder.supervisor?.peerDetached({
                protocolSessionId: SESSION_ID,
                peerPathId: PEER_PATH_ID,
                laneId: 7,
                laneEpoch: 1,
              })
              return
            }
            if (state.kind === 'idle' && !triggered) {
              sawIdle = true
              if (mode === 'sync-observer') {
                triggered = true
                contentActivation = holder.supervisor?.activate()
              }
            }
          },
        })
        holder.supervisor = supervisor

        const initial = scenario === 'owner-cancelled' ? supervisor.activate() : supervisor.browse()
        await turn()

        if (scenario === 'browse-ended') {
          attempts.settle(0, TRANSIENT)
        } else if (scenario === 'owner-cancelled') {
          initial.close()
        } else if (scenario === 'browse-detached') {
          attempts.settle(0, admitted(7, 1))
        } else {
          // Simulate synchronous lane detachment during publication before attempt.result resolves.
          expect(supervisor.peerDetached({
            attemptId: createPeerAttemptIdentity(identity(3)),
            protocolSessionId: SESSION_ID,
            peerPathId: PEER_PATH_ID,
            laneId: 7,
            laneEpoch: 1,
          })).toBe(true)
          attempts.settle(0, admitted(7, 1))
        }

        if (mode === 'queued-microtask') {
          for (let hop = 0; hop < 20 && !sawIdle; hop += 1) await Promise.resolve()
          expect(sawIdle).toBe(true)
          triggered = true
          contentActivation = supervisor.activate()
        }

        await turn()
        await supervisor.join()
        expect(sawIdle).toBe(true)
        expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
          .toEqual([[1, 1], [2, 1]])
        expect(supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
        contentActivation?.close()
        initial.close()
        await supervisor.close()
      }
    }
  })

  it('binds #task before synchronous startup hooks so re-entrant join() and cancel-reactivate stay consistent', async () => {
    const holder: { supervisor?: PeerRecoverySupervisor } = {}
    let observerJoined = false
    let factoryJoined = false
    const innerAttempts = new ScriptedAttempts(['pending'])
    const attempts: PeerRecoveryAttemptFactory = {
      createAttempt: (context) => {
        void holder.supervisor?.join().then(() => { factoryJoined = true })
        return innerAttempts.createAttempt(context)
      },
    }
    const { supervisor } = fixture([], {
      attempts,
      observeState: (state) => {
        if (state.kind === 'attempting') {
          void holder.supervisor?.join().then(() => { observerJoined = true })
        }
      },
    })
    holder.supervisor = supervisor

    const activation = supervisor.activate()
    await turn()
    expect(observerJoined).toBe(false)
    expect(factoryJoined).toBe(false)

    innerAttempts.settle(0, admitted(7, 1))
    await supervisor.join()
    await turn()
    expect(observerJoined).toBe(true)
    expect(factoryJoined).toBe(true)
    activation.close()
    await supervisor.close()

    // Synchronous close + re-activate from inside createAttempt during a network-rearmed
    // wave must still observe an active #task and queue the replacement wave.
    const reenterHolder: {
      supervisor: PeerRecoverySupervisor | undefined
      first: { close(): void } | undefined
      second: { close(): void } | undefined
    } = { supervisor: undefined, first: undefined, second: undefined }
    const innerReenter = new ScriptedAttempts([TRANSIENT, 'pending', admitted(9, 2)])
    const reenterAttempts: PeerRecoveryAttemptFactory = {
      createAttempt: (context) => {
        const handle = innerReenter.createAttempt(context)
        if (context.waveOrdinal === 2) {
          reenterHolder.first?.close()
          reenterHolder.second = reenterHolder.supervisor?.activate()
        }
        return handle
      },
    }
    const reenter = fixture([], {
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 4 }),
      attempts: reenterAttempts,
    })
    reenterHolder.supervisor = reenter.supervisor
    reenterHolder.first = reenter.supervisor.activate()
    await reenter.supervisor.join()
    expect(reenter.supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    reenter.supervisor.networkChanged()
    await turn()
    await reenter.supervisor.join()
    expect(innerReenter.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1], [3, 1]])
    expect(reenter.supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
    reenterHolder.second?.close()
    await reenter.supervisor.close()
  })
})

describe('PeerWaveRunner explicit synchronous startup', () => {
  it('settles synchronous startup exhaustion and terminal detachment explicitly without spurious idle states', async () => {
    const policy = createPeerRecoveryPolicy({
      negotiationBudgetMilliseconds: 40,
      admissionBudgetMilliseconds: 10,
      waveMaxAttempts: 1,
      waveElapsedBudgetMilliseconds: 100,
      sessionMaxAttempts: 4,
      sessionActiveElapsedBudgetMilliseconds: 150,
    })
    const budget = new PeerAttemptBudget(4, 150, 600_000)
    const states: PeerRecoveryState['kind'][] = []
    const { supervisor, clock } = fixture([admissionLimited(80), admitted()], {
      policy,
      budget,
      observeState: (state) => states.push(state.kind),
    })

    const first = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })

    // Reserve enough elapsed session budget from another path so Wave 2 starts (60ms >= 50ms
    // opportunity) but immediately exhausts synchronously because retainedDelay (80ms) > 60ms.
    const otherReservation = budget.reserveElapsed(clock.now(), 90)
    states.length = 0
    const second = supervisor.activate()
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-elapsed-budget' })
    expect(states).toEqual(['session-exhausted'])
    otherReservation.release(0, clock.now())
    first.close()
    second.close()
    await supervisor.close()

    // peerDetached racing sessionTerminated before its join microtask resolves settles directly
    // into session-stopped instead of leaving 'admitted' stale or flashing 'idle'.
    const detachStates: PeerRecoveryState['kind'][] = []
    const live = fixture([admitted(7, 1)], {
      observeState: (state) => detachStates.push(state.kind),
    })
    const liveActivation = live.supervisor.activate()
    await live.supervisor.join()
    detachStates.length = 0
    const termination = live.supervisor.sessionTerminated(Object.freeze({
      authority: 'protocol-session-terminal',
      code: 'generation-retired',
    }))
    expect(live.supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 1,
    })).toBe(true)
    expect(live.supervisor.state).toEqual({ kind: 'session-stopped', reason: 'generation-retired' })
    expect(detachStates).toEqual(['session-stopped'])
    await termination
    liveActivation.close()
    await live.supervisor.close()
  })

  it('handles synchronous cancellation inside preparing-ice, waiting-retry, and throwing createAttempt cleanly', async () => {
    // 1. Synchronous close + re-activate during preparing-ice queues the replacement wave cleanly.
    let releaseICE!: () => void
    const localVerification = new Promise<void>((resolve) => { releaseICE = resolve })
    const iceBudget = new PeerAttemptBudget(2, 360_000, 600_000)
    expect(iceBudget.takeAttempt(0)).toBe(true)
    expect(iceBudget.takeAttempt(0)).toBe(true)
    const iceHolder: {
      supervisor: PeerRecoverySupervisor | undefined
      first: { close(): void } | undefined
      second: { close(): void } | undefined
      reentered: boolean
    } = { supervisor: undefined, first: undefined, second: undefined, reentered: false }
    const ice = fixture([admitted(9, 2)], {
      budget: iceBudget,
      endpoints: { localVerification, current: defaultICEEndpointPool },
      observeState: (state) => {
        if (state.kind === 'preparing-ice' && !iceHolder.reentered) {
          iceHolder.reentered = true
          iceHolder.first?.close()
          iceHolder.second = iceHolder.supervisor?.activate()
        }
      },
    })
    iceHolder.supervisor = ice.supervisor
    iceHolder.first = ice.supervisor.activate()
    expect(ice.supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })
    await ice.clock.advance(300_000)
    expect(ice.supervisor.state.kind).toBe('preparing-ice')
    releaseICE()
    await turn()
    await ice.supervisor.join()
    expect(ice.attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[2, 1]])
    expect(ice.supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
    iceHolder.second?.close()
    await ice.supervisor.close()

    // 2. Synchronous cancellation inside retained-backoff waiting-retry settles immediately with no leaked timer.
    const backoffHolder: { activation: { close(): void } | undefined } = { activation: undefined }
    const backoff = fixture([admissionLimited(30), admitted()], {
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 }),
      observeState: (state) => {
        if (state.kind === 'waiting-retry' && state.reason === 'retained-backoff') {
          backoffHolder.activation?.close()
        }
      },
    })
    backoffHolder.activation = backoff.supervisor.activate()
    await backoff.supervisor.join()
    expect(backoff.supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })
    backoff.supervisor.networkChanged()
    expect(backoff.supervisor.state).toEqual({ kind: 'idle' })
    expect(backoff.clock.activeTimers).toBe(0)
    await backoff.supervisor.close()

    // 3. sessionTerminated invoked inside a throwing createAttempt settles directly to session-stopped.
    const termStates: PeerRecoveryState['kind'][] = []
    const termHolder: {
      supervisor: PeerRecoverySupervisor | undefined
      termination: Promise<void> | undefined
    } = { supervisor: undefined, termination: undefined }
    const term = fixture([], {
      attempts: {
        createAttempt: () => {
          termHolder.termination = termHolder.supervisor?.sessionTerminated(Object.freeze({
            authority: 'protocol-session-terminal',
            code: 'protocol-failure',
          }))
          throw new Error('aborted factory')
        },
      },
      observeState: (state) => termStates.push(state.kind),
    })
    termHolder.supervisor = term.supervisor
    const termActivation = term.supervisor.activate()
    await termHolder.termination
    expect(term.supervisor.state).toEqual({ kind: 'session-stopped', reason: 'protocol-failure' })
    expect(termStates).not.toContain('path-stopped')
    termActivation.close()
    await term.supervisor.close()
  })

  it('disposes rearm listeners on path-stopped, keeps shared network intact, and settles join on broken finish clock', async () => {
    const clock = new ManualClock()
    const windowTarget = new FakeEventTarget()
    const connection = new FakeNetworkConnection({ type: 'wifi', rtt: 50, downlink: 10 })
    const sharedNetwork = new PeerNetworkGeneration()
    const initialGeneration = sharedNetwork.id
    const pathPolicyFailure: PeerAttemptResult = Object.freeze({
      type: 'failed',
      failure: Object.freeze({ kind: 'local-policy', code: 'candidate-limit' }),
    })
    const stopped = fixture([pathPolicyFailure], {
      clock,
      network: sharedNetwork,
      rearmSource: new BrowserPeerRecoveryRearmSource({
        clock,
        windowTarget,
        connectionTarget: connection,
        isOnline: () => true,
      }),
    })
    const activation = stopped.supervisor.activate()
    await stopped.supervisor.join()
    expect(stopped.supervisor.state).toEqual({ kind: 'path-stopped', reason: 'local-policy' })
    expect(windowTarget.listenerCount('online')).toBe(0)
    expect(windowTarget.listenerCount('offline')).toBe(0)
    expect(connection.listenerCount('change')).toBe(0)
    stopped.supervisor.networkChanged()
    expect(sharedNetwork.id).toBe(initialGeneration)
    activation.close()
    await stopped.supervisor.close()
    stopped.supervisor.networkChanged()
    expect(sharedNetwork.id).toBe(initialGeneration)

    let breakClock = false
    const innerClock = new ManualClock()
    const flakyClock: PeerRecoveryClock = {
      now: () => (breakClock ? Number.NaN : innerClock.now()),
      sleep: (ms, signal) => innerClock.sleep(ms, signal),
    }
    const broken = fixture(['pending'], { clock: flakyClock })
    const brokenActivation = broken.supervisor.activate()
    await turn()
    breakClock = true
    broken.attempts.settle(0, admitted(7, 1))
    await broken.supervisor.join()
    expect(broken.supervisor.state).toEqual({ kind: 'path-stopped', reason: 'local-contract' })
    brokenActivation.close()
    await broken.supervisor.close()
  })

  it('skips createAttempt on synchronous attempting cancel and ignores non-authoritative results after cancellation', async () => {
    let created = 0
    const innerSyncCancel = new ScriptedAttempts([TRANSIENT])
    const syncCancelHolder: { activation: { close(): void } | undefined } = { activation: undefined }
    const syncCancel = fixture([], {
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 4 }),
      attempts: {
        createAttempt: (context) => {
          created += 1
          return innerSyncCancel.createAttempt(context)
        },
      },
      observeState: (state) => {
        if (state.kind === 'attempting' && state.waveOrdinal === 2) {
          syncCancelHolder.activation?.close()
        }
      },
    })
    syncCancelHolder.activation = syncCancel.supervisor.activate()
    await syncCancel.supervisor.join()
    expect(syncCancel.supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-attempt-budget' })
    syncCancel.supervisor.networkChanged()
    await syncCancel.supervisor.join()
    expect(created).toBe(1)
    expect(syncCancel.supervisor.state).toEqual({ kind: 'idle' })
    await syncCancel.supervisor.close()

    let unavailable = 0
    const racedHolder: { second?: { close(): void } } = {}
    const raced = fixture(['pending', admitted(9, 2)], {
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 4 }),
      onUnavailable: () => {
        unavailable += 1
        racedHolder.second?.close()
      },
    })
    const first = raced.supervisor.activate()
    await turn()
    // Settle a non-authoritative failure and cancel-reactivate in the same turn so
    // Promise.race resolves with the attempt result while the wave signal is aborted.
    raced.attempts.settle(0, TRANSIENT)
    first.close()
    racedHolder.second = raced.supervisor.activate()
    await turn()
    await raced.supervisor.join()
    expect(unavailable).toBe(0)
    expect(raced.attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    expect(raced.supervisor.state).toEqual({ kind: 'admitted', lane: { laneId: 9, laneEpoch: 2 } })
    racedHolder.second.close()
    await raced.supervisor.close()
  })
})

describe('BrowserPeerRecoveryRearmSource', () => {
  it('trailing-debounces companion online and connection.change events so one switch runs one wave and one generation rotation', async () => {
    const clock = new ManualClock()
    const windowTarget = new FakeEventTarget()
    const connection = new FakeNetworkConnection({ type: 'wifi', rtt: 50, downlink: 10 })
    let online = true
    const network = new PeerNetworkGeneration()
    const rearmSource = new BrowserPeerRecoveryRearmSource({
      clock,
      windowTarget,
      connectionTarget: connection,
      isOnline: () => online,
    })
    const { supervisor, attempts } = fixture(['pending', 'pending', admitted()], {
      clock,
      network,
      rearmSource,
    })
    const activation = supervisor.activate()
    await turn()

    await clock.advance(40_000)
    attempts.settle(0, TRANSIENT)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-elapsed-budget' })
    const initialGeneration = network.id

    // Simulate offline drop -> reconnect 500ms later with companion `online` + `connection.change` 1ms apart.
    online = false
    connection.type = 'none'
    windowTarget.emit('offline')
    connection.emit('change')
    await clock.advance(500)
    expect(attempts.contexts).toHaveLength(1)
    expect(network.id).toBe(initialGeneration)

    online = true
    connection.type = 'cellular'
    windowTarget.emit('online')
    await clock.advance(1)
    connection.emit('change')
    await clock.advance(BROWSER_REARM_DEBOUNCE_MILLISECONDS)

    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])
    const rearmedGeneration = network.id
    expect(rearmedGeneration).not.toBe(initialGeneration)

    // Wave 2 fails after 40s and stays quiescent instead of chaining Wave 3 from the companion event.
    await clock.advance(40_000)
    attempts.settle(1, TRANSIENT)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-elapsed-budget' })
    expect(attempts.contexts).toHaveLength(2)
    expect(network.id).toBe(rearmedGeneration)

    activation.close()
    await supervisor.close()
    expect(windowTarget.listenerCount('online')).toBe(0)
    expect(windowTarget.listenerCount('offline')).toBe(0)
    expect(connection.listenerCount('change')).toBe(0)
  })

  it('ignores Chromium RTT/downlink jitter during relay fallback and reacts to actual bearer switches', async () => {
    const clock = new ManualClock()
    const windowTarget = new FakeEventTarget()
    const desktopConnection = new FakeNetworkConnection({ effectiveType: '4g', rtt: 50, downlink: 10 })
    const desktopSource = new BrowserPeerRecoveryRearmSource({
      clock,
      windowTarget,
      connectionTarget: desktopConnection,
      isOnline: () => true,
    })
    let desktopNotifications = 0
    const unsubDesktop = desktopSource.subscribe(() => { desktopNotifications += 1 })

    // Routine RTT/downlink fluctuations on desktop Chrome (type === undefined) must not trigger rearms.
    for (const [rtt, downlink] of [[100, 8.5], [150, 6.2], [50, 10]] as const) {
      desktopConnection.rtt = rtt
      desktopConnection.downlink = downlink
      desktopConnection.emit('change')
      await clock.advance(2_000)
    }
    expect(desktopNotifications).toBe(0)
    unsubDesktop()

    // On mobile browsers where bearer type is exposed, same-bearer jitter is ignored while
    // wifi -> cellular triggers one debounced notification.
    const mobileConnection = new FakeNetworkConnection({ type: 'wifi', rtt: 50, downlink: 10 })
    const mobileSource = new BrowserPeerRecoveryRearmSource({
      clock,
      windowTarget,
      connectionTarget: mobileConnection,
      isOnline: () => true,
    })
    let mobileNotifications = 0
    const unsubMobile = mobileSource.subscribe(() => { mobileNotifications += 1 })

    mobileConnection.rtt = 150
    mobileConnection.emit('change')
    await clock.advance(BROWSER_REARM_DEBOUNCE_MILLISECONDS)
    expect(mobileNotifications).toBe(0)

    mobileConnection.type = 'cellular'
    mobileConnection.emit('change')
    await clock.advance(BROWSER_REARM_DEBOUNCE_MILLISECONDS)
    expect(mobileNotifications).toBe(1)

    // Brief online -> offline flap cancels the pending debounce before notifying.
    windowTarget.emit('online')
    await clock.advance(50)
    windowTarget.emit('offline')
    await clock.advance(BROWSER_REARM_DEBOUNCE_MILLISECONDS)
    expect(mobileNotifications).toBe(1)

    unsubMobile()
    expect(clock.activeTimers).toBe(0)
  })
})
