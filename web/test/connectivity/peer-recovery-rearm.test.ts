import { describe, expect, it } from 'vitest'
import { PeerSlotPool } from '../../src/session/peer-slots/slots'
import { PeerAttemptBudget } from '../../src/connectivity/peer-set/budget'
import {
  LOCAL_NETWORK_CHANGE_COALESCE_MILLISECONDS,
  MINIMUM_REARM_DELAY_MILLISECONDS,
} from '../../src/connectivity/peer-set/rearm'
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
  const clock = new ManualClock()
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

  it('coalesces companion local network events while keeping remote and local sources independent', async () => {
    const { supervisor, attempts, clock } = fixture(['pending', 'pending', 'pending', admitted()])
    const activation = supervisor.activate()
    await turn()

    // Under default budgets (120s wave, 85s opportunity), a 40s ICE timeout ends Wave 1.
    await clock.advance(40_000)
    attempts.settle(0, TRANSIENT)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-elapsed-budget' })

    // Simulate browser `online` followed 1ms later by `navigator.connection` `change`.
    await clock.advance(5_000)
    supervisor.networkChanged()
    await clock.advance(1)
    supervisor.networkChanged()
    await turn()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1]])

    // Wave 2 fails after 40s and must enter quiescent instead of immediately chaining Wave 3.
    await clock.advance(40_000)
    attempts.settle(1, TRANSIENT)
    await supervisor.join()
    expect(supervisor.state).toEqual({ kind: 'quiescent', reason: 'wave-elapsed-budget' })
    expect(attempts.contexts).toHaveLength(2)

    // Remote network-changed starts Wave 3; once Attempt 3 is in flight, a same-tick
    // local networkChanged is an independent source and still arms Wave 4 on failure.
    await clock.advance(LOCAL_NETWORK_CHANGE_COALESCE_MILLISECONDS)
    supervisor.pathChanged('network-changed')
    await turn()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1], [3, 1]])
    supervisor.networkChanged()

    await clock.advance(40_000)
    attempts.settle(2, TRANSIENT)
    await turn()
    await supervisor.join()
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [2, 1], [3, 1], [4, 1]])
    expect(supervisor.state.kind).toBe('admitted')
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

  it('never rearms a single-shot throughput path and preserves one-wave p2p-only termination', async () => {
    const throughput = fixture([TRANSIENT, admitted()], { purpose: 'throughput' })
    const throughputActivation = throughput.supervisor.activate()
    await throughput.supervisor.join()
    throughput.supervisor.pathChanged('network-changed')
    throughput.supervisor.networkChanged()
    await turn()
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
})
