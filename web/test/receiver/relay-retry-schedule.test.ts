import { afterEach, expect, it, vi } from 'vitest'
import { InitialJoinControl, runInitialJoin, type InitialJoinState } from '../../src/receiver/initial-join'
import { systemReconnectClock } from '../../src/receiver/recovery-clock'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'

afterEach(() => vi.useRealTimers())

it.each(['paused', 'waiting', 'continue'])('rechecks only the eligible route during %s', async mode => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const lifetime = new AbortController()
  const relayRecovery = new RelayRecovery(['receipt', 'busy'], clock)
  const states: InitialJoinState[] = []
  const dial = vi.fn(async (base: string) => {
    if (base === 'receipt' && Date.now() > 0) return 'connected'
    throw new RelayReceiverError('unavailable', { relayError: base === 'receipt'
      ? { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 }
      : { code: RELAY_ERROR.admission, retryAfterMilliseconds: 30_000 } })
  })
  const close = async () => undefined
  const task = runInitialJoin({
    signal: lifetime.signal, clock, control, relayRecovery, close,
    windowMilliseconds: mode === 'waiting' ? 60_000 : 30_000,
    onState: state => states.push(state),
    connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
  })
  try {
    await vi.advanceTimersByTimeAsync(0)
    expect(states.at(-1)).toMatchObject({
      kind: mode === 'waiting' ? 'waiting' : 'paused', reason: 'server', relayReport: 'partial-stop',
    })
    expect(states.at(-1)).not.toHaveProperty('cooldownUntil')
    if (mode === 'continue') control.request('continue')
    await vi.advanceTimersByTimeAsync(10)
    control.wake()
    await vi.advanceTimersByTimeAsync(10)
    expect(dial).toHaveBeenCalledTimes(2)
    control.request('retry')
    control.request('retry')
    await vi.advanceTimersByTimeAsync(0)
    expect(dial.mock.calls.map(([base]) => base)).toEqual(['receipt', 'busy', 'receipt'])
    await expect(task).resolves.toBe('connected')
    expect(vi.getTimerCount()).toBe(0)
  } finally {
    lifetime.abort()
    await task.catch(() => undefined)
  }
})

it.each(['stopped', 'stalled'])('keeps the scheduled dial when an early recheck is %s', async result => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const clock = { now: () => Date.now(), sleep: systemReconnectClock.sleep }
  const control = new InitialJoinControl()
  const lifetime = new AbortController()
  const transitions: string[] = []
  const relayRecovery = new RelayRecovery(['receipt', 'busy'], clock, {
    shareId: 'share', source: { current: event => {
      if (event.eventName === 'relay_eligibility') transitions.push(event.transition)
    } },
  })
  const states: InitialJoinState[] = []
  const dials: [string, number][] = []
  const dial = async (base: string) => {
    dials.push([base, clock.now()])
    if (base === 'busy' && clock.now() >= 30_000) return 'connected'
    if (base === 'receipt' && clock.now() > 0 && result === 'stalled') return new Promise<never>(() => undefined)
    throw new RelayReceiverError('unavailable', { relayError: base === 'receipt'
      ? { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 }
      : { code: RELAY_ERROR.accessUnavailable, retryAfterMilliseconds: 30_000 } })
  }
  const close = async () => undefined
  const task = runInitialJoin({
    signal: lifetime.signal, clock, control, relayRecovery, close,
    onState: state => states.push(state),
    connect: attempt => relayRecovery.race(attempt.signal, dial, close, attempt.intent),
  })
  try {
    await vi.advanceTimersByTimeAsync(0)
    control.request('continue')
    await vi.advanceTimersByTimeAsync(29_000)
    expect(states.at(-1)).toMatchObject({ kind: 'waiting', nextAttemptAt: 30_000 })
    control.request('retry')
    await vi.advanceTimersByTimeAsync(1_000)
    expect(dials).toEqual([['receipt', 0], ['busy', 0], ['receipt', 29_000], ['busy', 30_000]])
    await expect(task).resolves.toBe('connected')
    expect(transitions.filter(t => t.startsWith('cooldown'))).toEqual(['cooldown', 'cooldown_elapsed'])
    expect(transitions).toContain('stop_manual_retry')
    expect(transitions.includes('stop_restored')).toBe(result === 'stalled')
    expect(vi.getTimerCount()).toBe(0)
  } finally {
    lifetime.abort()
    await task.catch(() => undefined)
  }
})

it('discards the previous cooldown when a suspended tab wakes after the join deadline', async () => {
  let now = 0
  const clock = { now: () => now, sleep: async () => { now = 31_000 } }
  const states: InitialJoinState[] = []
  const lifetime = new AbortController()
  const task = runInitialJoin({
    signal: lifetime.signal, control: new InitialJoinControl(), clock,
    onState: state => {
      states.push(state)
      if (state.kind === 'paused') lifetime.abort()
    },
    connect: async () => {
      throw new RelayReceiverError('retry later', { relayError: { code: RELAY_ERROR.admission, retryAfterMilliseconds: 1_000 } })
    },
    close: async () => undefined,
  })
  await expect(task).rejects.toMatchObject({ name: 'AbortError' })
  expect(states.at(-2)).toMatchObject({ kind: 'waiting', reason: 'server' })
  expect(states.at(-1)).toEqual({ kind: 'paused', reason: 'timeout' })
})

it('reports a timeout on an expired handshake window', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(0)
  const lifetime = new AbortController()
  const states: InitialJoinState[] = []
  const task = runInitialJoin({
    signal: lifetime.signal, control: new InitialJoinControl(), windowMilliseconds: 1_000,
    clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
    onState: state => states.push(state),
    connect: () => new Promise<never>(() => undefined), close: async () => undefined,
  })
  try {
    await vi.advanceTimersByTimeAsync(1_000)
    expect(states.at(-1)).toEqual({ kind: 'paused', reason: 'timeout' })
  } finally {
    lifetime.abort()
    await task.catch(() => undefined)
  }
})
