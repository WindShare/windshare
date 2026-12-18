import { readFileSync } from 'node:fs'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { BandwidthWaitError } from '../../src/contracts/capacity'
import { InitialJoinControl, InitialJoinUnavailableError, runInitialJoin, type InitialJoinState } from '../../src/receiver/initial-join'
import type { RecoveryObservation } from '../../src/receiver/recovery-observation'
import { resolveLinkRelays } from '../../src/application/network/resolve'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { MemoryDirectoryCache } from '../../src/network/directory-cache'
import { NetworkDirectory } from '../../src/network/directory'
import type { NetworkRoot } from '../../src/network/contracts/node-directory'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { SenderObjectError } from '../../src/crypto/sender-object'
import { RecoveryWake } from '../../src/receiver/recovery-wake'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { isRelayAccessDenied } from '../../src/receiver/recovery-failure'
import { systemReconnectClock } from '../../src/receiver/recovery-clock'

const directoryVectors = JSON.parse(readFileSync(new URL('../../../testdata/network/directory.json', import.meta.url), 'utf8')) as {
  network: string; now: string; roots: NetworkRoot[]; entries: { name: string; envelope: unknown; valid: boolean }[]
}
function directoryEnvelope(name: string): string {
  return JSON.stringify(directoryVectors.entries.find(entry => entry.name === name)!.envelope)
}

afterEach(() => vi.useRealTimers())

const unavailable = () => new RelayReceiverError('not found', { relayError: {
  code: RELAY_ERROR.notFound, retryAfterMilliseconds: 0,
} })

function advancingClock() {
  let now = 0
  return { now: () => now, sleep: async (milliseconds: number, signal: AbortSignal) => {
    signal.throwIfAborted()
    now += milliseconds
  } }
}

describe('initial receiver waiting', () => {
  it('reaches the sender after backoff without AbortSignal.any', async () => {
    vi.stubGlobal('AbortSignal', class extends EventTarget {})
    const clock = advancingClock()
    const connect = vi.fn().mockRejectedValueOnce(unavailable()).mockResolvedValue('connected')

    await expect(runInitialJoin({
      signal: new AbortController().signal, clock, connect, close: async () => undefined,
    })).resolves.toBe('connected')
    expect(connect).toHaveBeenCalledTimes(2)
    expect(clock.now()).toBeGreaterThan(0)
  })

  it('retries NotFound inside a finite window and reports temporary unavailability', async () => {
    const connect = vi.fn(async () => { throw unavailable() })
    await expect(runInitialJoin({ signal: new AbortController().signal, clock: advancingClock(),
      windowMilliseconds: 1_000, connect, close: async () => undefined,
    })).rejects.toBeInstanceOf(InitialJoinUnavailableError)
    expect(connect.mock.calls.length).toBeGreaterThan(1)
    expect(connect.mock.calls.length).toBeLessThan(8)
  })

  it('holds one join until explicit continued waiting and recovers without reacquiring input', async () => {
    const control = new InitialJoinControl()
    let continuing = false
    let attemptsAfterChoice = 0
    const states: InitialJoinState[] = []
    const result = await runInitialJoin({ signal: new AbortController().signal, clock: advancingClock(),
      windowMilliseconds: 1_000, control, close: async () => undefined,
      connect: async () => {
        if (!continuing || ++attemptsAfterChoice < 3) throw unavailable()
        return 'authenticated-session'
      },
      onState: state => {
        states.push(state)
        if (state.kind === 'paused') {
          continuing = true
          control.request('continue')
        }
      },
    })
    expect(result).toBe('authenticated-session')
    expect(states.filter(state => state.kind === 'paused')).toHaveLength(1)
    expect(states).toContainEqual({ kind: 'connecting', mode: 'continuous' })
  })

  it('keeps a partial stop visible through retries and continued waiting without retiring the missing route', async () => {
    const clock = advancingClock()
    const relayRecovery = new RelayRecovery(['stopped', 'missing'], clock)
    const control = new InitialJoinControl()
    const states: InitialJoinState[] = []
    const close = async () => undefined
    let continuing = false
    const dial = vi.fn(async (base: string) => {
      if (base === 'stopped') throw new RelayReceiverError('stopped', {
        relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 },
      })
      if (!continuing) throw unavailable()
      return 'connected'
    })
    const result = await runInitialJoin({
      clock, control, relayRecovery, close, windowMilliseconds: 1_000, signal: new AbortController().signal,
      connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
      onState: state => {
        states.push(state)
        if (state.kind === 'paused') {
          continuing = true
          control.request('continue')
        }
      },
    })
    expect(result).toBe('connected')
    expect(states[0]?.relayReport).toBeUndefined()
    expect(states.slice(1).every(state => state.relayReport === 'partial-stop')).toBe(true)
    expect(states.at(-1)).toMatchObject({ kind: 'connecting', mode: 'continuous' })
    expect(dial.mock.calls.filter(([base]) => base === 'stopped')).toHaveLength(1)
    expect(dial.mock.calls.filter(([base]) => base === 'missing').length).toBeGreaterThan(2)
  })

  it.each([{ bases: ['one'] }, { bases: ['one', 'two'] }])('ends the initial join immediately when $bases deny access', async ({ bases }) => {
    const clock = advancingClock()
    const relayRecovery = new RelayRecovery(bases, clock)
    const dial = vi.fn(async () => { throw new RelayReceiverError('Access denied', { relayError: {
        code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0,
      } }) })
    const close = async () => undefined
    const error: unknown = await runInitialJoin({
      clock, signal: new AbortController().signal, relayRecovery, close,
      connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
    }).catch((cause: unknown) => cause)
    expect(isRelayAccessDenied(error)).toBe(true)
    expect(clock.now()).toBe(0)
    expect(dial).toHaveBeenCalledTimes(bases.length)
  })

  it('cancels paused join ownership without another dial', async () => {
    const controller = new AbortController()
    const control = new InitialJoinControl()
    const connect = vi.fn(async () => { throw unavailable() })
    const reason = new DOMException('Cancelled by user', 'AbortError')
    const task = runInitialJoin({ signal: controller.signal, clock: advancingClock(), windowMilliseconds: 100,
      connect, close: async () => undefined, control,
      onState: state => { if (state.kind === 'paused') controller.abort(reason) },
    })
    await expect(task).rejects.toBe(reason)
    const calls = connect.mock.calls.length
    control.request('retry')
    expect(connect).toHaveBeenCalledTimes(calls)
  })

  it('preserves the node retry deadline when users retry during bandwidth waits', async () => {
    vi.useFakeTimers()
    const control = new InitialJoinControl()
    const connect = vi.fn()
      .mockRejectedValueOnce(new RelayReceiverError('capacity exhausted', { relayError: {
        code: RELAY_ERROR.admission, retryAfterMilliseconds: 30_000,
      } }))
      .mockResolvedValue('authenticated-session')
    const task = runInitialJoin({
      signal: new AbortController().signal,
      clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
      windowMilliseconds: 60_000, control, connect, close: async () => undefined,
    })
    await vi.advanceTimersByTimeAsync(0)
    control.request('retry')
    await vi.advanceTimersByTimeAsync(29_999)
    expect(connect).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    await expect(task).resolves.toBe('authenticated-session')
    expect(connect).toHaveBeenCalledTimes(2)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('rejects descriptor authentication failures immediately', async () => {
    const failure = new SenderObjectError('signature', 'Invalid sender signature')
    const connect = vi.fn(async () => { throw failure })
    await expect(runInitialJoin({ signal: new AbortController().signal, clock: advancingClock(),
      connect, close: async () => undefined,
    })).rejects.toBe(failure)
    expect(connect).toHaveBeenCalledTimes(1)
  })

  it('bounds an unresponsive complete handshake and disposes late success', async () => {
    vi.useFakeTimers()
    let resolve!: (value: string) => void
    const work = new Promise<string>(accepted => { resolve = accepted })
    const close = vi.fn(async () => undefined)
    const task = runInitialJoin({ signal: new AbortController().signal,
      clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
      windowMilliseconds: 1_000, connect: async () => work, close,
    })
    const result = expect(task).rejects.toBeInstanceOf(InitialJoinUnavailableError)
    await vi.advanceTimersByTimeAsync(1_001)
    await result
    resolve('late')
    await vi.advanceTimersByTimeAsync(0)
    expect(close).toHaveBeenCalledWith('late')
    expect(vi.getTimerCount()).toBe(0)
  })

  it('recovers an unknown alias link on explicit retry after offline directory backoff', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(0)
    const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
    const control = new InitialJoinControl()
    const lifetime = new AbortController()
    const vectorNow = Date.parse(directoryVectors.now)
    let offline = true
    let directoryCalls = 0
    const directory = new NetworkDirectory({
      network: directoryVectors.network,
      roots: directoryVectors.roots,
      mirrors: ['https://mirror.example/directory'],
      now: () => vectorNow,
      monotonicNow: () => Date.now(),
      cache: new MemoryDirectoryCache(),
      fetch: async () => {
        directoryCalls++
        if (offline) throw new Error('offline')
        return new Response(directoryEnvelope('valid'))
      },
    })
    try {
      // Seed failure backoff (60s after two failures) before opening the new-alias link.
      await expect(directory.refresh()).rejects.toThrow('offline')
      expect(directoryCalls).toBe(1)

      const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
      const candidates = resolveLinkRelays({ ...key, relays: [], nodeAliases: ['jp1'] }, directory)
      const relayRecovery = new RelayRecovery(candidates, clock)
      const states: InitialJoinState[] = []
      const dial = vi.fn(async (relayBase: string) => `connected:${relayBase}`)
      const close = async () => undefined
      let task: Promise<string> | undefined
      try {
        task = runInitialJoin({
          clock, control, signal: lifetime.signal, relayRecovery, close,
          connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
          onState: state => states.push(state),
        })

        // Opening the link performs one explicit probe; automatic retries inside the 30s window stay in backoff.
        await vi.advanceTimersByTimeAsync(30_000)
        expect(states.at(-1)).toMatchObject({ kind: 'paused', reason: 'unreachable' })
        expect(directoryCalls).toBe(2)
        expect(dial).not.toHaveBeenCalled()

        // Network recovers while still well inside the 60s directory backoff; clicking Retry must recover immediately.
        offline = false
        control.request('retry')
        await vi.advanceTimersByTimeAsync(0)
        await expect(task).resolves.toBe('connected:https://jp1.example')
        expect(directoryCalls).toBe(3)
        expect(dial).toHaveBeenCalledTimes(1)
      } finally {
        lifetime.abort()
        await task?.catch(() => undefined)
      }
    } finally {
      directory.close()
    }
  })

  it('wakes an active offline initial join on browser online without bypassing server cooldowns', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(0)
    const online = new EventTarget()
    vi.stubGlobal('addEventListener', online.addEventListener.bind(online))
    vi.stubGlobal('removeEventListener', online.removeEventListener.bind(online))
    const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
    const control = new InitialJoinControl()
    const lifetime = new AbortController()
    const vectorNow = Date.parse(directoryVectors.now)
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
    let offline = true
    let directoryCalls = 0
    const directory = new NetworkDirectory({
      network: directoryVectors.network,
      roots: directoryVectors.roots,
      mirrors: ['https://mirror.example/directory'],
      now: () => vectorNow,
      monotonicNow: () => Date.now(),
      cache: new MemoryDirectoryCache(),
      fetch: async () => {
        directoryCalls++
        if (offline) throw new Error('offline')
        return new Response(directoryEnvelope('valid'))
      },
    })
    let task: Promise<string> | undefined
    let cooledTask: Promise<string> | undefined
    try {
      const candidates = resolveLinkRelays({ ...key, relays: [], nodeAliases: ['jp1'] }, directory)
      const relayRecovery = new RelayRecovery(candidates, clock)
      const dial = vi.fn(async (relayBase: string) => `connected:${relayBase}`)
      const close = async () => undefined
      const transitions: string[] = []
      task = runInitialJoin({
        clock, control, signal: lifetime.signal, relayRecovery, close,
        observe: event => transitions.push(event.transition),
        connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
      })

      await vi.advanceTimersByTimeAsync(5_000)
      expect(dial).not.toHaveBeenCalled()
      expect(directoryCalls).toBe(1)

      offline = false
      online.dispatchEvent(new Event('online'))
      await vi.advanceTimersByTimeAsync(0)
      await expect(task).resolves.toBe('connected:https://jp1.example')
      expect(directoryCalls).toBe(2)
      expect(transitions).not.toContain('retry_requested')

      // Online events must still honor mandatory relay RetryAfter cooldowns.
      const cooledConnect = vi.fn()
        .mockRejectedValueOnce(new RelayReceiverError('capacity exhausted', { relayError: {
          code: RELAY_ERROR.admission, retryAfterMilliseconds: 30_000,
        } }))
        .mockResolvedValue('after-cooldown')
      cooledTask = runInitialJoin({
        clock, signal: lifetime.signal, windowMilliseconds: 60_000,
        connect: cooledConnect, close: async () => undefined,
      })
      await vi.advanceTimersByTimeAsync(0)
      online.dispatchEvent(new Event('online'))
      await vi.advanceTimersByTimeAsync(29_999)
      expect(cooledConnect).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(1)
      await expect(cooledTask).resolves.toBe('after-cooldown')
    } finally {
      lifetime.abort()
      await Promise.allSettled([task, cooledTask])
      directory.close()
      vi.unstubAllGlobals()
    }
  })
})

it('does not terminate initial join when a known relay stops while another alias is still unresolved', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const lifetime = new AbortController()
  const vectorNow = Date.parse(directoryVectors.now)
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
  let offline = true
  const directory = new NetworkDirectory({
    network: directoryVectors.network,
    roots: directoryVectors.roots,
    mirrors: ['https://mirror.example/directory'],
    now: () => vectorNow,
    monotonicNow: () => Date.now(),
    cache: new MemoryDirectoryCache(),
    fetch: async () => {
      if (offline) throw new Error('offline')
      return new Response(directoryEnvelope('valid'))
    },
  })
  let task: Promise<string> | undefined
  try {
    const candidates = resolveLinkRelays({ ...key, relays: ['https://stopped.example'], nodeAliases: ['jp1'] }, directory)
    const relayRecovery = new RelayRecovery(candidates, clock)
    const states: InitialJoinState[] = []
    const dial = vi.fn(async (relayBase: string) => {
      if (relayBase === 'https://stopped.example') {
        throw new RelayReceiverError('share stopped', {
          relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 },
        })
      }
      return `connected:${relayBase}`
    })
    const close = async () => undefined
    task = runInitialJoin({
      clock, control, signal: lifetime.signal, relayRecovery, close,
      connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
      onState: state => states.push(state),
    })

    await vi.advanceTimersByTimeAsync(30_000)
    expect(states.at(-1)).toMatchObject({ kind: 'paused', reason: 'unreachable' })
    expect(dial.mock.calls.map(([base]) => base)).toEqual(['https://stopped.example'])

    offline = false
    control.request('retry')
    await vi.advanceTimersByTimeAsync(0)
    await expect(task).resolves.toBe('connected:https://jp1.example')
    expect(dial.mock.calls.map(([base]) => base)).toEqual([
      'https://stopped.example', 'https://stopped.example', 'https://jp1.example',
    ])
  } finally {
    lifetime.abort()
    await task?.catch(() => undefined)
    directory.close()
  }
})

it('coalesces retry requests for existing waits and releases delay timers on cancellation', async () => {
  vi.useFakeTimers()
  const wake = new RecoveryWake()
  const lifetime = new AbortController()
  expect(wake.request()).toBe(false)
  const waiting = wake.sleep(systemReconnectClock, 30_000, lifetime.signal)
  expect(wake.request()).toBe(true)
  expect(wake.request()).toBe(false)
  await waiting
  expect(vi.getTimerCount()).toBe(0)
  const next = wake.sleep(systemReconnectClock, 30_000, lifetime.signal)
  const stopped = expect(next).rejects.toMatchObject({ name: 'AbortError' })
  lifetime.abort()
  await stopped
  expect(vi.getTimerCount()).toBe(0)
})

it('does not interrupt an in-flight attempt, extend the initial window, or leak explicitRetry on manual retry', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }

  // 1. Slow healthy handshake survives manual retry calls and succeeds cleanly.
  const control = new InitialJoinControl()
  const close = vi.fn(async () => undefined)
  let resolveFirst!: (value: string) => void
  let firstSignal: AbortSignal | undefined
  let calls = 0
  const task = runInitialJoin({
    clock,
    control,
    windowMilliseconds: 10_000,
    signal: new AbortController().signal,
    close,
    connect: attempt => {
      calls += 1
      firstSignal = attempt.signal
      return new Promise<string>(resolve => { resolveFirst = resolve })
    },
  })

  await vi.advanceTimersByTimeAsync(4_000)
  control.request('retry')
  await vi.advanceTimersByTimeAsync(0)
  expect(firstSignal?.aborted).toBe(false)
  expect(calls).toBe(1)

  resolveFirst('session-1')
  await expect(task).resolves.toBe('session-1')
  expect(close).not.toHaveBeenCalled()

  // 2. Stray retry while connecting neither leaks explicitRetry nor extends the deadline.
  vi.setSystemTime(0)
  const failingControl = new InitialJoinControl()
  const lifetime = new AbortController()
  const states: InitialJoinState[] = []
  const explicitFlags: boolean[] = []
  let rejectFirst!: (reason: unknown) => void
  let failingCalls = 0
  const failingTask = runInitialJoin({
    clock,
    control: failingControl,
    windowMilliseconds: 10_000,
    signal: lifetime.signal,
    close: async () => undefined,
    onState: state => states.push(state),
    connect: attempt => {
      failingCalls += 1
      explicitFlags.push(attempt.intent === 'retry')
      if (failingCalls === 1) return new Promise<string>((_resolve, reject) => { rejectFirst = reject })
      return Promise.reject(unavailable())
    },
  })
  try {
    await vi.advanceTimersByTimeAsync(4_000)
    failingControl.request('retry')
    await vi.advanceTimersByTimeAsync(2_000)
    rejectFirst(unavailable())
    await vi.advanceTimersByTimeAsync(100)
    expect(failingCalls).toBe(2)
    expect(explicitFlags).toEqual([false, false])

    await vi.advanceTimersByTimeAsync(3_900)
    expect(states.at(-1)).toMatchObject({ kind: 'paused', reason: 'unreachable' })
    expect(Date.now()).toBe(10_000)
  } finally {
    lifetime.abort()
    await failingTask.catch(() => undefined)
  }
  expect(vi.getTimerCount()).toBe(0)
})

it('releases client backoff immediately on manual retry without extending the initial join window', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const lifetime = new AbortController()
  const states: InitialJoinState[] = []
  const transitions: string[] = []
  const explicitFlags: boolean[] = []
  let calls = 0
  const task = runInitialJoin({
    clock,
    control,
    windowMilliseconds: 10_000,
    signal: lifetime.signal,
    close: async () => undefined,
    onState: state => states.push(state),
    observe: event => transitions.push(event.transition),
    connect: async attempt => {
      calls += 1
      explicitFlags.push(attempt.intent === 'retry')
      throw unavailable()
    },
  })
  try {
    // Backoffs: 100 + 200 + 400 + 800 = 1500ms, then attempt 5 enters a 1600ms backoff wait.
    await vi.advanceTimersByTimeAsync(1_500)
    expect(calls).toBe(5)
    expect(states.at(-1)).toEqual({
      kind: 'waiting',
      mode: 'initial',
      reason: 'unreachable',
      nextAttemptAt: 3_100,
      delayMilliseconds: 1_600,
    })

    control.request('retry')
    await vi.advanceTimersByTimeAsync(0)
    expect(calls).toBe(6)
    expect(explicitFlags.at(-1)).toBe(true)
    expect(transitions).toContain('retry_requested')

    // The window still expires at the original 10s deadline despite the manual wake.
    await vi.advanceTimersByTimeAsync(8_500)
    expect(states.at(-1)).toMatchObject({ kind: 'paused', reason: 'unreachable' })
    expect(Date.now()).toBe(10_000)
  } finally {
    lifetime.abort()
    await task.catch(() => undefined)
  }
  expect(vi.getTimerCount()).toBe(0)
})

it('releases continuous sender-waiting backoff immediately on manual retry', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const states: InitialJoinState[] = []
  let allowSuccess = false
  const task = runInitialJoin({
    clock,
    control,
    windowMilliseconds: 1_000,
    signal: new AbortController().signal,
    close: async () => undefined,
    onState: state => {
      states.push(state)
      if (state.kind === 'paused') control.request('continue')
    },
    connect: async () => {
      if (!allowSuccess) throw unavailable()
      return 'connected-after-wake'
    },
  })

  // Cross a full jittered retry interval. The initial deadline no longer applies after Continue.
  await vi.advanceTimersByTimeAsync(40_000)
  expect(states.at(-1)).toMatchObject({
    kind: 'waiting',
    mode: 'continuous',
    reason: 'unreachable',
    nextAttemptAt: expect.any(Number),
  })

  allowSuccess = true
  control.request('retry')
  await vi.advanceTimersByTimeAsync(0)
  await expect(task).resolves.toBe('connected-after-wake')
  expect(vi.getTimerCount()).toBe(0)
})

it('publishes every backoff wait honestly without hiding sub-second delays in the domain layer', async () => {
  const states: InitialJoinState[] = []
  let attempts = 0
  const result = await runInitialJoin({
    signal: new AbortController().signal,
    clock: advancingClock(),
    windowMilliseconds: 10_000,
    close: async () => undefined,
    onState: state => states.push(state),
    connect: async () => {
      attempts += 1
      if (attempts < 7) throw unavailable()
      return 'connected'
    },
  })
  expect(result).toBe('connected')
  const waits = states.filter((state): state is Extract<InitialJoinState, { kind: 'waiting' }> => state.kind === 'waiting')
  expect(waits.map(wait => wait.delayMilliseconds)).toEqual([100, 200, 400, 800, 1_600, 3_200])
  expect(waits.every(wait => wait.mode === 'initial' && wait.reason === 'unreachable' && wait.cooldownUntil === undefined)).toBe(true)
})

it.each([
  { code: RELAY_ERROR.accessUnavailable, reason: 'server' },
  { code: RELAY_ERROR.starting, reason: 'share_not_ready' },
])('preserves $reason across an immediate pause and explicit continued waiting', async ({ code, reason }) => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const relayRecovery = new RelayRecovery(['only'], clock)
  const states: InitialJoinState[] = []
  const observations: RecoveryObservation[] = []
  const dial = vi.fn()
    .mockRejectedValueOnce(new RelayReceiverError('retry later', { relayError: { code, retryAfterMilliseconds: 30_000 } }))
    .mockResolvedValue('connected-after-continue')
  const close = async () => undefined
  const task = runInitialJoin({
    clock, control, relayRecovery, close, signal: new AbortController().signal,
    connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
    onState: state => states.push(state),
    observe: observation => observations.push(observation),
  })

  await vi.advanceTimersByTimeAsync(0)
  expect(states.at(-1)).toEqual({ kind: 'paused', reason, cooldownUntil: 30_000 })
  expect(observations.at(-1)).toMatchObject({ transition: 'paused', pauseReason: reason, delayMilliseconds: 30_000 })
  control.request('retry')
  await vi.advanceTimersByTimeAsync(1_000)
  expect(dial).toHaveBeenCalledTimes(1)
  expect(states.at(-1)?.kind).toBe('paused')

  control.request('continue')
  await vi.advanceTimersByTimeAsync(0)
  expect(states.at(-1)).toEqual({
    kind: 'waiting', mode: 'continuous', reason,
    nextAttemptAt: 30_000, delayMilliseconds: 29_000, cooldownUntil: 30_000,
  })
  expect(observations.at(-1)).toMatchObject({ transition: 'waiting', waitReason: reason, delayMilliseconds: 29_000 })
  await vi.advanceTimersByTimeAsync(28_999)
  expect(dial).toHaveBeenCalledTimes(1)
  await vi.advanceTimersByTimeAsync(1)
  await expect(task).resolves.toBe('connected-after-continue')
  expect(states.at(-1)).toEqual({ kind: 'connecting', mode: 'continuous' })
  expect(vi.getTimerCount()).toBe(0)
})

it('pauses immediately when the next backoff outlives the initial window instead of advertising a fake retry countdown', async () => {
  const clock = advancingClock()
  const control = new InitialJoinControl()
  const controller = new AbortController()
  const states: InitialJoinState[] = []
  const observations: RecoveryObservation[] = []
  let pausedAt: number | undefined
  const reason = new DOMException('Inspect paused state', 'AbortError')
  const task = runInitialJoin({
    signal: controller.signal,
    clock,
    control,
    close: async () => undefined,
    connect: async () => { throw unavailable() },
    onState: state => {
      states.push(state)
      if (state.kind === 'paused') {
        pausedAt = clock.now()
        controller.abort(reason)
      }
    },
    observe: observation => observations.push(observation),
  })
  await expect(task).rejects.toBe(reason)
  expect(pausedAt).toBe(26_300)
  expect(states.at(-2)).toEqual({ kind: 'connecting', mode: 'initial' })
  expect(states.at(-1)).toEqual({ kind: 'paused', reason: 'unreachable' })
  for (let index = 0; index < states.length; index += 1) {
    const state = states[index]!
    if (state.kind !== 'waiting') continue
    expect(state.nextAttemptAt).toBeLessThan(30_000)
    expect(states[index + 1]).toEqual({ kind: 'connecting', mode: 'initial' })
  }
  expect(observations.at(-2)).toMatchObject({ transition: 'attempt_failed', attempt: 11, phase: 'initial' })
  expect(observations.at(-1)).toMatchObject({ transition: 'paused', pauseReason: 'unreachable', attempt: 11, phase: 'initial' })
  expect(observations.at(-1)?.waitReason).toBeUndefined()
  expect(observations.at(-1)?.delayMilliseconds).toBeUndefined()
})

it('pauses immediately with active cooldown when client backoff outlives the initial window even if cooldown ends earlier', async () => {
  const clock = advancingClock()
  const control = new InitialJoinControl()
  const states: InitialJoinState[] = []
  let pausedAt: number | undefined
  let attempts = 0
  const result = await runInitialJoin({
    signal: new AbortController().signal,
    clock,
    control,
    close: async () => undefined,
    connect: async () => {
      attempts += 1
      if (attempts <= 10) throw unavailable()
      if (attempts === 11) throw new BandwidthWaitError(2_000, new Error('busy'))
      return 'connected-after-cooldown'
    },
    onState: state => {
      states.push(state)
      if (state.kind === 'paused') {
        pausedAt = clock.now()
        control.request('continue')
      }
    },
  })
  expect(result).toBe('connected-after-cooldown')
  expect(pausedAt).toBe(26_300)
  const pausedIndex = states.findIndex(state => state.kind === 'paused')
  expect(pausedIndex).toBeGreaterThan(0)
  expect(states[pausedIndex - 1]).toEqual({ kind: 'connecting', mode: 'initial' })
  expect(states[pausedIndex]).toEqual({ kind: 'paused', reason: 'bandwidth', cooldownUntil: 28_300 })
  expect(states[pausedIndex + 1]).toEqual({
    kind: 'waiting',
    mode: 'continuous',
    reason: 'bandwidth',
    nextAttemptAt: 28_300,
    delayMilliseconds: 2_000,
    cooldownUntil: 28_300,
  })
  expect(states[pausedIndex + 2]).toEqual({ kind: 'connecting', mode: 'continuous' })
  expect(clock.now()).toBe(28_300)
})

it('reports distinct sleep outcomes for elapsed timers, passive wakes, and explicit retries', async () => {
  vi.useFakeTimers()
  const control = new InitialJoinControl()
  const lifetime = new AbortController()

  const elapsed = control.sleep(systemReconnectClock, 1_000, lifetime.signal)
  await vi.advanceTimersByTimeAsync(1_000)
  await expect(elapsed).resolves.toBe('elapsed')

  const woken = control.sleep(systemReconnectClock, 10_000, lifetime.signal)
  control.wake()
  // A retry after the waiter has already been released must not reclassify the wake.
  control.request('retry')
  await expect(woken).resolves.toBe('wake')

  const retried = control.sleep(systemReconnectClock, 10_000, lifetime.signal)
  control.request('retry')
  control.wake()
  await expect(retried).resolves.toBe('retry')

  // Extending the wait must not turn the next elapsed sleep into a retry.
  const choice = control.wait(lifetime.signal, () => { control.request('continue') })
  await expect(choice).resolves.toBe('continue')
  const afterWait = control.sleep(systemReconnectClock, 500, lifetime.signal)
  await vi.advanceTimersByTimeAsync(500)
  await expect(afterWait).resolves.toBe('elapsed')

  const aborted = control.sleep(systemReconnectClock, 10_000, lifetime.signal)
  const expectedAbort = expect(aborted).rejects.toMatchObject({ name: 'AbortError' })
  lifetime.abort()
  await expectedAbort
  expect(vi.getTimerCount()).toBe(0)
})
