import { describe, expect, it } from 'vitest'
import { PeerSlotPool } from '../../src/session/peer-slots/slots'
import { PeerAttemptBudget } from '../../src/connectivity/peer-set/budget'
import { PeerRecoveryWave } from '../../src/connectivity/peer-set/wave'
import { PeerSet } from '../../src/connectivity/peer-set/peer-set'
import { defaultICEEndpointPool } from '../../src/connectivity/ice-policy/defaults'
import { ICE_PREPARATION_BUDGET_MS } from '../../src/connectivity/peer-set/profile-planner'

import type { PeerRecoveryTraceEvent } from '../../src/connectivity/diagnostics'
import { LANE_REJECT } from '../../src/session/lane-codec'
import { PEER_OPERATION_CODE } from '../../src/session/message'
import {
  createPeerAttemptIdentity,
  createPeerPathIdentityValue,
  createProtocolSessionIdentity,
} from '../../src/session/identities'
import type {
  PeerAttemptCancellationOwner,
  PeerAttemptResult,
} from '../../src/connectivity/peer-failure'
import {
  DEFAULT_PEER_RECOVERY_POLICY,
  DEFAULT_PEER_ADMISSION_BUDGET_MILLISECONDS,
  DEFAULT_PEER_NEGOTIATION_BUDGET_MILLISECONDS,
  MAXIMUM_PEER_ADMISSION_BUDGET_MILLISECONDS,
  PEER_RECOVERY_SESSION_ACTIVE_ELAPSED_BUDGET_MILLISECONDS,
  PeerRecoverySupervisor,
  calculatePeerRetryDelay,
  createPeerRecoveryPolicy,
  type PeerAttemptContext,
  type PeerAttemptHandle,
  type PeerRecoveryAttemptFactory,
  type PeerRecoveryClock,
  type PeerRecoveryRearmSource,
  type PeerRecoverySupervisorOptions,
} from '../../src/connectivity/peer-set/path'

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

const SESSION_ID = createProtocolSessionIdentity(identity(1))
const PEER_PATH_ID = createPeerPathIdentityValue(identity(2))

describe('demand-driven peer set', () => {
  it('publishes failure and retry transitions even when the state observer throws', async () => {
    const states: { kind: string; reason?: string }[] = []
    const { supervisor, clock } = fixture([TRANSIENT, admitted()], {
      observeState: state => { states.push(state); throw new Error('presentation failure') },
    })
    const activation = supervisor.activate()
    await turn()
    expect(states.at(-1)).toMatchObject({ kind: 'waiting-retry', reason: 'transport-loss' })
    await clock.advance(5_000)
    await supervisor.join()
    expect(states.map(state => state.kind)).toEqual(['attempting', 'waiting-retry', 'attempting', 'admitted'])
    activation.close()
    await supervisor.close()
  })

  it('waits through more than three busy replies without spending negotiation allowance', async () => {
    const busy: PeerAttemptResult = { type: 'failed', failure: {
      kind: 'authenticated-peer-operation', code: PEER_OPERATION_CODE.capacity,
    } }
    const budget = new PeerAttemptBudget()
    const { supervisor, attempts, clock } = fixture([busy, busy, busy, busy, admitted()], { budget })
    const content = supervisor.activate()
    await turn()
    for (let i = 0; i < 4; i++) await clock.advance(5_000)
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(5)
    expect(attempts.contexts.every(context => context.waveOrdinal === 1)).toBe(true)
    expect(budget.available(clock.now()).attempts).toBe(7)
    expect(supervisor.state.kind).toBe('admitted')
    content.close()
    await supervisor.close()
  })

  it('retains the elapsed deadline when the sender remains busy', async () => {
    const busy: PeerAttemptResult = { type: 'failed', failure: {
      kind: 'authenticated-peer-operation', code: PEER_OPERATION_CODE.capacity,
    } }
    const { supervisor, attempts, clock } = fixture([busy, busy, busy, busy, busy])
    const content = supervisor.activate()
    await turn()
    await clock.advance(120_000)
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('quiescent')
    content.close()
    await supervisor.close()
  })

  it('shares pending ICE preparation with content and charges only the resulting attempt', async () => {
    let finish!: () => void
    const ready = new Promise<void>(resolve => { finish = resolve })
    const { supervisor, attempts, events } = fixture([admitted()], {
      endpoints: { localVerification: ready, current: defaultICEEndpointPool },
    })
    const browse = supervisor.browse()
    const content = supervisor.activate()
    browse.close()
    expect(supervisor.pending).toBe(true)
    expect(supervisor.sessionAttemptCount).toBe(0)
    finish()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(1)
    expect(events.filter(event => event.stage === 'wave-started')).toHaveLength(1)
    expect(supervisor.state.kind).toBe('admitted')
    content.close()
    await supervisor.close()
  })

  it.each(['timeout', 'failed'] as const)('keeps the first browse attempt usable after ICE preparation %s', async outcome => {
    const { supervisor, attempts, clock, events } = fixture([admitted()], {
      endpoints: {
        localVerification: outcome === 'timeout' ? new Promise<void>(() => {}) : Promise.reject(new Error('cache unavailable')),
        current: defaultICEEndpointPool,
      },
    })
    const browse = supervisor.browse()
    if (outcome === 'timeout') await clock.advance(ICE_PREPARATION_BUDGET_MS)
    await supervisor.join()
    expect(events).toContainEqual(expect.objectContaining({ stage: 'ice-preparation', outcome }))
    expect(attempts.contexts[0]?.iceProfile?.urls.length).toBeGreaterThan(0)
    browse.close()
    await supervisor.close()
  })

  it('cancels a pending ICE wait without spending an attempt or waiting for the cache', async () => {
    const { supervisor, attempts } = fixture([], {
      endpoints: { localVerification: new Promise<void>(() => {}), current: defaultICEEndpointPool },
    })
    supervisor.browse().close()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(0)
    expect(supervisor.state.kind).toBe('idle')
    await supervisor.close()
  })

  it('takes over browse negotiation without replacing it and releases the idle lane at expiry', async () => {
    const released: number[] = []
    const { supervisor, attempts, clock } = fixture(['pending'], {
      releaseLane: (lane) => released.push(lane.laneId),
    })
    const browse = supervisor.browse()
    await turn()
    const content = supervisor.activate()
    browse.close()
    expect(attempts.contexts).toHaveLength(1)
    expect(attempts.cancellations).toEqual([])
    attempts.settle(0, admitted())
    await supervisor.join()
    content.close()
    await clock.advance(29_999)
    expect(released).toEqual([])
    await clock.advance(1)
    expect(released).toEqual([7])
    expect(supervisor.state.kind).toBe('idle')
    await supervisor.close()
  })

  it('does not retry browse-only failures or run a second browse prewarm', async () => {
    const { supervisor, attempts, clock } = fixture([TRANSIENT])
    const browse = supervisor.browse()
    await supervisor.join()
    await clock.advance(600_000)
    browse.close()
    supervisor.browse().close()
    expect(attempts.contexts).toHaveLength(1)
    await supervisor.close()
  })

  it('shares admission tokens between independent paths and replacement sessions', async () => {
    const budget = new PeerAttemptBudget(2, 360_000, 600_000)
    const clock = new ManualClock()
    const peers = new PeerSet()
    const first = new ScriptedAttempts(['pending'])
    const second = new ScriptedAttempts(['pending'])
    const path = peers.add({ protocolSessionId: SESSION_ID, peerPathId: PEER_PATH_ID,
      attempts: first, budget, clock })
    const other = peers.add({ protocolSessionId: SESSION_ID,
      peerPathId: createPeerPathIdentityValue(identity(9)), attempts: second, budget, clock })
    const content = path.activate()
    const otherContent = other.activate()
    await turn()
    expect(first.contexts).toHaveLength(1)
    expect(second.contexts).toHaveLength(1)
    content.close()
    await path.join()
    expect(second.cancellations).toEqual([])
    otherContent.close()
    await peers.close()
    const replacement = new PeerRecoverySupervisor({
      slot: new PeerSlotPool().acquire(),
      protocolSessionId: createProtocolSessionIdentity(identity(10)), peerPathId: PEER_PATH_ID,
      attempts: new ScriptedAttempts(['pending']), budget, clock,
    })
    const nextContent = replacement.activate()
    expect(replacement.state.kind).toBe('session-exhausted')
    await clock.advance(300_000)
    await turn()
    expect(replacement.state.kind).toBe('attempting')
    nextContent.close()
    await replacement.close()
  })
})

describe('wave notice and terminal authority', () => {
  it('replays browse-terminal and session-terminal outcomes to subsequent content activations', async () => {
    let unavailable = 0
    const { supervisor, attempts } = fixture([PATH_POLICY], { onUnavailable: () => { unavailable++ } })
    const browse = supervisor.browse()
    await supervisor.join()
    const content = supervisor.activate()
    expect(unavailable).toBe(2)
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('path-stopped')
    content.close()
    browse.close()
    await supervisor.close()
    const later = supervisor.activate()
    expect(unavailable).toBe(3)
    expect(supervisor.state.kind).toBe('session-stopped')
    later.close()
  })

  it('preserves a delayed final opportunity in the original wave without notices resetting its budget', async () => {
    const { supervisor, attempts, clock } = fixture([TRANSIENT, TRANSIENT, 'pending'])
    const activation = supervisor.activate()
    await turn()
    await clock.advance(500)
    expect(attempts.contexts).toHaveLength(2)
    await clock.advance(9_499)
    expect(attempts.contexts).toHaveLength(2)
    supervisor.pathChanged('mapping-ready')
    supervisor.pathChanged('network-changed')
    await clock.advance(1)
    expect(attempts.contexts.map((context) => [context.waveOrdinal, context.waveAttemptOrdinal]))
      .toEqual([[1, 1], [1, 2], [1, 3]])
    expect(attempts.cancellations).toEqual([])
    activation.close()
    await supervisor.close()
  })

  it('wakes a scheduled final opportunity when a late pinhole opens', async () => {
    const { supervisor, attempts, clock } = fixture([TRANSIENT, TRANSIENT, 'pending'])
    const activation = supervisor.activate()
    await turn()
    await clock.advance(500)
    await clock.advance(4_500)
    expect(attempts.contexts).toHaveLength(2)
    supervisor.pathChanged('mapping-ready')
    supervisor.pathChanged('mapping-ready')
    await turn()
    expect(attempts.contexts.map(context => context.waveAttemptOrdinal)).toEqual([1, 2, 3])
    await clock.advance(5_000)
    expect(attempts.contexts).toHaveLength(3)
    expect(attempts.cancellations).toEqual([])
    activation.close()
    await supervisor.close()
  })

  it('preserves the authenticated retry deadline when a mapping arrives during backoff', async () => {
    const { supervisor, attempts, clock } = fixture([TRANSIENT, admissionLimited(4_000), 'pending'])
    const activation = supervisor.activate()
    await turn()
    await clock.advance(500)
    await clock.advance(2_000)
    supervisor.pathChanged('mapping-ready')
    await clock.advance(1_999)
    expect(attempts.contexts).toHaveLength(2)
    await clock.advance(1)
    expect(attempts.contexts).toHaveLength(3)
    activation.close()
    await supervisor.close()
  })

  it('rejects waitForRetry when aborted as minimum or delayed sleep finishes', async () => {
    const noticeClock = new ManualClock()
    const noticeWave = new PeerRecoveryWave(1, 0, DEFAULT_PEER_RECOVERY_POLICY, new PeerAttemptBudget(8, 360_000, 600_000))
    const noticeAbort = new AbortController()
    const noticeWait = noticeWave.waitForRetry(noticeClock, noticeAbort.signal, 10_000, 1_000)
    noticeWave.notice('mapping-ready')
    const noticeAdvance = noticeClock.advance(1_000)
    noticeAbort.abort('last-activation')
    await expect(noticeWait).rejects.toBe('last-activation')
    await noticeAdvance
    noticeWave.release(1_000)

    const delayedClock = new ManualClock()
    const delayedWave = new PeerRecoveryWave(2, 0, DEFAULT_PEER_RECOVERY_POLICY, new PeerAttemptBudget(8, 360_000, 600_000))
    const delayedAbort = new AbortController()
    const delayedWait = delayedWave.waitForRetry(delayedClock, delayedAbort.signal, 10_000, 1_000)
    await delayedClock.advance(1_000)
    const delayedAdvance = delayedClock.advance(9_000)
    delayedAbort.abort('runtime-stop')
    await expect(delayedWait).rejects.toBe('runtime-stop')
    await delayedAdvance
    delayedWave.release(10_000)
  })

  it('settles owner cancellation instead of quiescing when cancellation races retry completion', async () => {
    for (const scenario of ['noticed-delayed', 'single-phase'] as const) {
      let unavailable = 0
      const script: AttemptScript[] = scenario === 'noticed-delayed'
        ? [TRANSIENT, TRANSIENT, 'pending']
        : [TRANSIENT, 'pending']
      const { supervisor, attempts, clock, events } = fixture(script, {
        onUnavailable: () => { unavailable += 1 },
        policy: createPeerRecoveryPolicy({ waveElapsedBudgetMilliseconds: 15_000 }),
      })
      const activation = supervisor.activate()
      await turn()
      if (scenario === 'noticed-delayed') {
        await clock.advance(500)
        await clock.advance(500)
        supervisor.pathChanged('mapping-ready')
      }
      expect(supervisor.state.kind).toBe('waiting-retry')
      const advancing = clock.advance(15_000)
      activation.close()
      await advancing
      await supervisor.join()

      expect(supervisor.state.kind).toBe('idle')
      expect(unavailable).toBe(0)
      expect(events.some(event => event.stage === 'wave-quiesced')).toBe(false)
      expect(attempts.contexts).toHaveLength(scenario === 'noticed-delayed' ? 2 : 1)
      await supervisor.close()
    }
  })

  it('keeps active ICE and the same wave after repeated authenticated and local network notices', async () => {
    const { supervisor, attempts, clock } = fixture(['pending', TRANSIENT, 'pending'])
    const activation = supervisor.activate()
    await turn()
    for (let index = 0; index < 5; index++) {
      await clock.advance(1)
      supervisor.pathChanged(index % 2 ? 'mapping-ready' : 'network-changed')
      supervisor.networkChanged()
    }
    expect(attempts.contexts).toHaveLength(1)
    expect(attempts.cancellations).toEqual([])
    attempts.settle(0, TRANSIENT)
    await turn()
    await clock.advance(500)
    await clock.advance(1000)
    expect(attempts.contexts.map((context) => context.waveOrdinal)).toEqual([1, 1, 1])
    activation.close()
    await supervisor.close()
  })

  it('suppresses path notices without content demand or after direct admission', async () => {
    const { supervisor, attempts, clock } = fixture([admitted()])
    supervisor.pathChanged()
    supervisor.networkChanged()
    expect(attempts.contexts).toHaveLength(0)
    const activation = supervisor.activate()
    await supervisor.join()
    for (let index = 0; index < 4; index++) {
      await clock.advance(1)
      supervisor.pathChanged()
      supervisor.networkChanged()
    }
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })

  it('never overwrites session termination with a queued admitted result', async () => {
    const released: number[] = []
    const { supervisor, attempts } = fixture(['pending'], { releaseLane: (lane) => released.push(lane.laneId) })
    const activation = supervisor.activate()
    await turn()
    attempts.settle(0, admitted())
    const closed = supervisor.sessionTerminated({ authority: 'protocol-session-terminal', code: 'generation-retired' })
    await closed
    expect(supervisor.state.kind).toBe('session-stopped')
    expect(attempts.contexts).toHaveLength(1)
    expect(released).toEqual([7])
    activation.close()
  })
})

const TRANSIENT: PeerAttemptResult = Object.freeze({
  type: 'failed',
  failure: Object.freeze({
    kind: 'local-transient',
    phase: 'negotiation',
    reason: 'transport-loss',
  }),
})

const PATH_POLICY: PeerAttemptResult = Object.freeze({
  type: 'failed',
  failure: Object.freeze({
    kind: 'local-policy',
    code: 'candidate-limit',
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
  readonly sleeps: number[] = []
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
    this.sleeps.push(milliseconds)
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

type AttemptScript =
  | PeerAttemptResult
  | 'pending'
  | ((context: PeerAttemptContext) => PeerAttemptResult)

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
    let result: Promise<PeerAttemptResult>
    if (scripted === 'pending') {
      result = new Promise((resolve) => this.#pending.set(index, resolve))
    } else {
      result = Promise.resolve(typeof scripted === 'function' ? scripted(context) : scripted)
    }
    return {
      attemptId: createPeerAttemptIdentity(identity(index + 3)),
      result,
      cancel: (owner) => {
        this.cancellations.push(owner)
        this.#pending.get(index)?.(Object.freeze({
          type: 'lifecycle-cancelled',
          owner,
        }))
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

class RearmSource implements PeerRecoveryRearmSource {
  #listener: (() => void) | undefined

  subscribe(listener: () => void): () => void {
    this.#listener = listener
    return () => { this.#listener = undefined }
  }

  emit(): void {
    this.#listener?.()
  }
}

function fixture(
  script: AttemptScript[],
  overrides: Partial<PeerRecoverySupervisorOptions> = {},
): {
  readonly supervisor: PeerRecoverySupervisor
  readonly attempts: ScriptedAttempts
  readonly clock: ManualClock
  readonly events: PeerRecoveryTraceEvent[]
} {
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
      ...(overrides.policy !== undefined && overrides.policy.waveElapsedBudgetMilliseconds < 85_000
        ? { policy: createPeerRecoveryPolicy({ ...overrides.policy,
          negotiationBudgetMilliseconds: 1, admissionBudgetMilliseconds: 1 }) } : {}),
    }),
  }
}

async function turn(): Promise<void> {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}

describe('v2 peer recovery policy', () => {
  it('freezes the authoritative phase and cumulative recovery defaults', () => {
    expect(DEFAULT_PEER_NEGOTIATION_BUDGET_MILLISECONDS).toBe(65_000)
    expect(DEFAULT_PEER_ADMISSION_BUDGET_MILLISECONDS).toBe(20_000)
    expect(MAXIMUM_PEER_ADMISSION_BUDGET_MILLISECONDS).toBe(25_000)
    expect(DEFAULT_PEER_RECOVERY_POLICY).toMatchObject({
      waveMaxAttempts: 3,
      waveElapsedBudgetMilliseconds: 120_000,
      sessionMaxAttempts: 8,
      sessionActiveElapsedBudgetMilliseconds:
        PEER_RECOVERY_SESSION_ACTIVE_ELAPSED_BUDGET_MILLISECONDS,
      retryInitialBackoffMilliseconds: 1_000,
      retryBackoffMultiplier: 2,
      retryBackoffMaximumMilliseconds: 8_000,
      retryJitterMinimumFactor: 0.5,
      retryJitterMaximumFactor: 1,
    })
    expect(Object.isFrozen(DEFAULT_PEER_RECOVERY_POLICY)).toBe(true)
  })

  it('calculates equal-jitter edges, exponential caps, and RetryAfter as a lower bound', () => {
    const policy = DEFAULT_PEER_RECOVERY_POLICY
    expect(calculatePeerRetryDelay(policy, 0, 0)).toBe(500)
    expect(calculatePeerRetryDelay(policy, 0, 1)).toBe(1_000)
    expect(calculatePeerRetryDelay(policy, 4, 1)).toBe(8_000)
    expect(calculatePeerRetryDelay(policy, 0, 0, 12_000)).toBe(12_000)
  })

  it.each([
    { negotiationBudgetMilliseconds: 0 },
    { admissionBudgetMilliseconds: 25_001 },
    { waveMaxAttempts: 9, sessionMaxAttempts: 8 },
    {
      waveElapsedBudgetMilliseconds: 61_000,
      sessionActiveElapsedBudgetMilliseconds: 60_000,
    },
    { retryJitterMinimumFactor: 0 },
    { retryJitterMinimumFactor: 0.8, retryJitterMaximumFactor: 0.7 },
    { retryJitterMaximumFactor: 1.1 },
  ])('rejects an invalid recovery configuration %#', (override) => {
    expect(() => createPeerRecoveryPolicy(override)).toThrow(RangeError)
  })
})

describe('v2 peer recovery supervisor', () => {
  it('precharges an attempt and carries phase budgets through its consumer-side port', async () => {
    const { supervisor, attempts } = fixture([admitted()])
    const activation = supervisor.activate()
    await supervisor.join()

    expect(attempts.contexts).toHaveLength(1)
    expect(attempts.contexts[0]).toMatchObject({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      waveOrdinal: 1,
      waveAttemptOrdinal: 1,
      sessionAttemptOrdinal: 1,
      negotiationBudgetMilliseconds: 65_000,
      admissionBudgetMilliseconds: 20_000,
    })
    expect(supervisor.sessionAttemptCount).toBe(1)
    expect(supervisor.state).toEqual({
      kind: 'admitted',
      lane: { laneId: 7, laneEpoch: 1 },
    })

    activation.close()
    expect(supervisor.state.kind).toBe('admitted')
    await supervisor.close()
  })

  it('keeps exactly one task and attempt slot across duplicate activations', async () => {
    const { supervisor, attempts } = fixture(['pending'])
    const first = supervisor.activate()
    const second = supervisor.activate()
    await turn()

    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('attempting')

    first.close()
    expect(attempts.cancellations).toEqual([])
    second.close()
    await supervisor.join()
    expect(attempts.cancellations).toContain('last-activation')
    expect(supervisor.state.kind).toBe('idle')
  })

  it('honors authenticated RetryAfter across activation cancellation and reopening', async () => {
    const policy = createPeerRecoveryPolicy({
      retryInitialBackoffMilliseconds: 2,
      retryBackoffMaximumMilliseconds: 8,
      waveElapsedBudgetMilliseconds: 100,
      sessionActiveElapsedBudgetMilliseconds: 1_000,
    })
    const { supervisor, attempts, clock, events } = fixture([
      admissionLimited(30),
      admitted(7, 2),
    ], { policy })

    const first = supervisor.activate()
    await turn()
    expect(supervisor.state).toMatchObject({
      kind: 'waiting-retry',
      delayMilliseconds: 30,
    })
    first.close()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('idle')

    const second = supervisor.activate()
    await turn()
    expect(attempts.contexts).toHaveLength(1)
    await clock.advance(29)
    expect(attempts.contexts).toHaveLength(1)
    await clock.advance(1)
    await supervisor.join()

    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state.kind).toBe('admitted')
    expect(events.filter((event) => event.stage === 'backoff-scheduled')).toEqual([
      expect.objectContaining({
        localDelayMilliseconds: 1,
        authenticatedRetryAfterMilliseconds: 30,
        effectiveDelayMilliseconds: 30,
      }),
    ])
    second.close()
    await supervisor.close()
  })

  it('retains authenticated not-before authority when the current wave is already exhausted', async () => {
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 1,
      sessionMaxAttempts: 2,
      waveElapsedBudgetMilliseconds: 100,
      sessionActiveElapsedBudgetMilliseconds: 1_000,
    })
    const { supervisor, attempts, clock } = fixture([
      admissionLimited(30),
      admitted(7, 2),
    ], { policy })
    const first = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('quiescent')

    const rearm = supervisor.activate()
    await turn()
    expect(supervisor.state).toMatchObject({
      kind: 'waiting-retry',
      delayMilliseconds: 30,
    })
    expect(attempts.contexts).toHaveLength(1)

    await clock.advance(29)
    expect(attempts.contexts).toHaveLength(1)
    await clock.advance(1)
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state.kind).toBe('admitted')

    first.close()
    rearm.close()
    await supervisor.close()
  })

  it('rejects stale phase changes from a replaced attempt', async () => {
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 2,
      sessionMaxAttempts: 2,
      retryInitialBackoffMilliseconds: 1,
      retryBackoffMaximumMilliseconds: 1,
      retryJitterMinimumFactor: 1,
      retryJitterMaximumFactor: 1,
      waveElapsedBudgetMilliseconds: 100,
      sessionActiveElapsedBudgetMilliseconds: 1_000,
    })
    const { supervisor, attempts, clock } = fixture([TRANSIENT, 'pending'], { policy })
    const activation = supervisor.activate()
    await turn()
    await clock.advance(98)
    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state).toMatchObject({ kind: 'attempting', phase: 'negotiation' })

    attempts.contexts[0]?.phaseChanged('admission')
    expect(supervisor.state).toMatchObject({ kind: 'attempting', phase: 'negotiation' })

    activation.close()
    await supervisor.join()
  })

  it('quiesces at a wave attempt ceiling and rearms only on a later activation edge', async () => {
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 2,
      sessionMaxAttempts: 3,
      retryInitialBackoffMilliseconds: 1,
      retryBackoffMaximumMilliseconds: 1,
      retryJitterMinimumFactor: 1,
      retryJitterMaximumFactor: 1,
      waveElapsedBudgetMilliseconds: 100,
      sessionActiveElapsedBudgetMilliseconds: 1_000,
    })
    const { supervisor, attempts, clock } = fixture([
      TRANSIENT,
      TRANSIENT,
      TRANSIENT,
    ], { policy })
    const first = supervisor.activate()
    await turn()
    await clock.advance(98)
    await supervisor.join()

    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state).toEqual({
      kind: 'quiescent',
      reason: 'wave-attempt-budget',
    })

    const rearm = supervisor.activate()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(3)
    expect(supervisor.state).toEqual({
      kind: 'session-exhausted',
      reason: 'session-attempt-budget',
    })

    first.close()
    rearm.close()
  })

  it('counts active wave time and temporarily quiesces when elapsed tokens are depleted', async () => {
    const policy = createPeerRecoveryPolicy({
      waveElapsedBudgetMilliseconds: 10,
      sessionActiveElapsedBudgetMilliseconds: 15,
    })
    const rearm = new RearmSource()
    const { supervisor, attempts, clock } = fixture(['pending', 'pending'], {
      policy,
      rearmSource: rearm,
    })
    supervisor.activate()
    await turn()
    await clock.advance(10)
    await supervisor.join()
    expect(supervisor.state).toEqual({
      kind: 'quiescent',
      reason: 'wave-elapsed-budget',
    })
    expect(supervisor.sessionActiveElapsedMilliseconds).toBe(10)

    await clock.advance(1_000)
    expect(supervisor.sessionActiveElapsedMilliseconds).toBe(10)

    rearm.emit()
    await turn()
    expect(attempts.contexts).toHaveLength(2)
    await clock.advance(6)
    await supervisor.join()
    expect(supervisor.state).toEqual({
      kind: 'session-exhausted',
      reason: 'session-elapsed-budget',
    })

    rearm.emit()
    supervisor.activate()
    await turn()
    expect(attempts.contexts).toHaveLength(2)
  })

  it('coalesces network rearm events and never rearms a permanent path stop', async () => {
    const policy = createPeerRecoveryPolicy({
      waveMaxAttempts: 1,
      sessionMaxAttempts: 3,
    })
    const rearm = new RearmSource()
    const { supervisor, attempts } = fixture([TRANSIENT, PATH_POLICY], {
      policy,
      rearmSource: rearm,
    })
    supervisor.activate()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('quiescent')

    rearm.emit()
    rearm.emit()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state).toEqual({
      kind: 'path-stopped',
      reason: 'local-policy',
    })

    rearm.emit()
    supervisor.activate()
    await turn()
    expect(attempts.contexts).toHaveLength(2)
  })

  it('recovers exact detachment through the same wave with a session-selected lane', async () => {
    const { supervisor, attempts, events } = fixture([
      admitted(7, 1),
      admitted(9, 2),
    ])
    const activation = supervisor.activate()
    await supervisor.join()

    expect(supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 0,
    })).toBe(false)
    expect(supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 1,
    })).toBe(true)
    await supervisor.join()

    expect(attempts.contexts).toHaveLength(2)
    expect(supervisor.state).toEqual({
      kind: 'admitted',
      lane: { laneId: 9, laneEpoch: 2 },
    })
    expect(events.filter((event) => event.stage === 'peer-detached')).toHaveLength(1)

    activation.close()
    await supervisor.close()
  })

  it('does not recover a warm admitted lane after detachment without demand', async () => {
    const { supervisor, attempts } = fixture([admitted(7, 1)])
    const activation = supervisor.activate()
    await supervisor.join()
    activation.close()

    expect(supervisor.peerDetached({
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      laneId: 7,
      laneEpoch: 1,
    })).toBe(true)
    expect(supervisor.state.kind).toBe('idle')
    expect(attempts.contexts).toHaveLength(1)

    const later = supervisor.activate()
    await turn()
    expect(attempts.contexts).toHaveLength(2)
    later.close()
    await supervisor.join()
  })

  it('contains trace exceptions and exposes no relay or session mutation authority', async () => {
    let relayClosures = 0
    let sessionClosures = 0
    const attempts = new ScriptedAttempts([TRANSIENT])
    const clock = new ManualClock()
    const options = {
      slot: new PeerSlotPool().acquire(),
      protocolSessionId: SESSION_ID,
      peerPathId: PEER_PATH_ID,
      attempts,
      clock,
      random: () => 0,
      policy: createPeerRecoveryPolicy({ waveMaxAttempts: 1 }),
      trace: { current: () => { throw new Error('synthetic trace failure') } },
      closeRelay: () => { relayClosures += 1 },
      closeSession: () => { sessionClosures += 1 },
    } satisfies PeerRecoverySupervisorOptions & {
      readonly closeRelay: () => void
      readonly closeSession: () => void
    }
    const supervisor = new PeerRecoverySupervisor(options)
    supervisor.activate()
    await supervisor.join()

    expect(supervisor.state.kind).toBe('quiescent')
    expect(relayClosures).toBe(0)
    expect(sessionClosures).toBe(0)
  })

  it('reflects explicit ProtocolSession terminal authority and cancels owned work', async () => {
    const { supervisor, attempts } = fixture(['pending'])
    supervisor.activate()
    await turn()

    await supervisor.sessionTerminated(Object.freeze({
      authority: 'protocol-session-terminal',
      code: 'protocol-failure',
    }))

    expect(attempts.cancellations).toContain('runtime-stop')
    expect(supervisor.state).toEqual({
      kind: 'session-stopped',
      reason: 'protocol-failure',
    })
  })
})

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

  it('rearms after the final attempt fails when a remote or local network change arrived mid-attempt', async () => {
    for (const source of ['remote', 'local'] as const) {
      const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
      const { supervisor, attempts, events } = fixture(['pending', admitted()], { policy })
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
    let activeTimers = 0
    const inner = new ManualClock()
    const trackedClock: PeerRecoveryClock = {
      now: () => inner.now(),
      sleep: (ms, signal) => {
        activeTimers += 1
        return inner.sleep(ms, signal).finally(() => { activeTimers -= 1 })
      },
    }
    const policy = createPeerRecoveryPolicy({ waveMaxAttempts: 1, sessionMaxAttempts: 3 })
    const { supervisor } = fixture([TRANSIENT, admitted()], { policy, clock: trackedClock })
    const activation = supervisor.activate()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('quiescent')
    expect(activeTimers).toBe(1)

    supervisor.pathChanged('network-changed')
    await turn()
    await supervisor.join()
    expect(supervisor.state.kind).toBe('admitted')
    expect(activeTimers).toBe(0)
    activation.close()
    await supervisor.close()
  })

  it('keeps the session-exhausted refill timer intact on network-changed when budget is still exhausted', async () => {
    let unavailable = 0
    const budget = new PeerAttemptBudget(1, 360_000, 60_000)
    expect(budget.takeAttempt(0)).toBe(true)
    const clock = new ManualClock()
    const { supervisor, attempts, events } = fixture([admitted()], {
      budget,
      clock,
      onUnavailable: () => { unavailable += 1 },
    })
    const activation = supervisor.activate()
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })
    expect(unavailable).toBe(1)
    expect(events.filter((event) => event.stage === 'session-budget-exhausted')).toHaveLength(1)

    // Advance to 10s before refill (< 30s minimum rearm delay); network-changed must not postpone it.
    await clock.advance(50_000)
    supervisor.pathChanged('network-changed')
    await turn()
    expect(supervisor.state).toEqual({ kind: 'session-exhausted', reason: 'session-attempt-budget' })
    expect(attempts.contexts).toHaveLength(0)
    expect(unavailable).toBe(1)
    expect(events.filter((event) => event.stage === 'session-budget-exhausted')).toHaveLength(1)

    // Original 60s refill timer fires on schedule at t = 60_000ms.
    await clock.advance(10_000)
    await turn()
    await supervisor.join()
    expect(attempts.contexts).toHaveLength(1)
    expect(supervisor.state.kind).toBe('admitted')
    activation.close()
    await supervisor.close()
  })
})

it('authenticated path notices cannot reset the current wave attempt count', async () => {
  const { supervisor, attempts, clock } = fixture(['pending'])
  const activation = supervisor.activate()
  await turn()
  for (let i = 0; i < 4; i++) {
    await clock.advance(1)
    supervisor.pathChanged()
    for (let j = 0; j < 6; j++) await turn()
  }
  const contexts = attempts.contexts.map(c => ({wave: c.waveOrdinal, attempt: c.waveAttemptOrdinal}))
  activation.close()
  await supervisor.close()
  expect(contexts.length, JSON.stringify(contexts)).toBeLessThanOrEqual(3)
})
