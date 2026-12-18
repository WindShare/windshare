import { describe, expect, it, vi } from 'vitest'
import { firstUsableRelay, RelayEndpointFailure } from '../../src/receiver/relay-selection/race'
import { StaleShareInstanceError, recoveryDecision, isRelayAccessDenied, isShareRecoveryFailure, isTerminalRecoveryFailure } from '../../src/receiver/recovery-failure'
import { BandwidthWaitError } from '../../src/contracts/capacity'
import type { RelayEligibilityTraceEvent } from '../../src/session/diagnostics'
import { receiverRelayBases, RelayCandidates } from '../../src/receiver/relay-selection/candidates'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { RELAY_ERROR, RelayProtocolError, type RelayErrorCode } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((accept) => { resolve = accept })
  return { promise, resolve }
}

describe('first usable relay', () => {
  it('does not delay known paths for an unknown directory alias', async () => {
    const expansion = deferred<readonly string[]>()
    const source = new RelayCandidates(['known'], expansion.promise)
    const connect = vi.fn(async (endpoint: string) => endpoint)
    expect(await firstUsableRelay(source, new AbortController().signal, connect, async () => undefined)).toBe('known')
    expansion.resolve(['later'])
    await source.settled
    expect(connect).toHaveBeenCalledTimes(1)
  })
  it('admits a newly resolved alias after the explicit endpoint fails', async () => {
    const expansion = deferred<readonly string[]>()
    const source = new RelayCandidates(['unavailable'], expansion.promise)
    const result = firstUsableRelay(source, new AbortController().signal, async endpoint => {
      if (endpoint === 'unavailable') throw new Error('node disabled')
      return endpoint
    }, async () => undefined)
    expansion.resolve(['resolved'])
    await expect(result).resolves.toBe('resolved')
  })
  it('rejects authenticated identity failures beside a stalled endpoint and disposes its late result', async () => {
    const slow = deferred<string>()
    const failure = new StaleShareInstanceError('Authenticated descriptor changed')
    const close = vi.fn(async () => undefined)
    let stalledSignal: AbortSignal | undefined
    const task = firstUsableRelay(['stalled', 'invalid'], new AbortController().signal,
      async (endpoint, signal) => {
        if (endpoint === 'invalid') throw failure
        stalledSignal = signal
        return slow.promise
      }, close, { fatal: isShareRecoveryFailure })
    await expect(task).rejects.toMatchObject({
      name: RelayEndpointFailure.name, relayIdentity: 'invalid', cause: failure,
    })
    expect(stalledSignal?.aborted).toBe(true)
    slow.resolve('late-session')
    await vi.waitFor(() => expect(close).toHaveBeenCalledWith('late-session'))
  })

  it('returns the first authenticated result without waiting for earlier slow endpoints and closes late losers', async () => {
    const slow = deferred<string>()
    const aborted: AbortSignal[] = []
    const close = vi.fn(async () => undefined)
    const value = await firstUsableRelay(['slow', 'fast'], new AbortController().signal,
      async (endpoint, signal) => {
        if (endpoint === 'slow') { aborted.push(signal); return slow.promise }
        return 'fast-connected'
      }, close)
    expect(value).toBe('fast-connected')
    expect(aborted[0]?.aborted).toBe(true)
    expect(close).not.toHaveBeenCalled()
    slow.resolve('slow-connected')
    await slow.promise
    await Promise.resolve()
    await Promise.resolve()
    expect(close).toHaveBeenCalledWith('slow-connected')
  })

  it('keeps a cooling endpoint eligible for future recovery after the remaining endpoint is rejected', async () => {
    let now = 0
    const recovery = new RelayRecovery(['official', 'independent'], { now: () => now })
    const signal = new AbortController().signal
    const close = async () => undefined
    const connect = vi.fn(async (base: string) => {
      if (base === 'independent') {
        if (now === 0) throw new Error('Independent relay temporarily unavailable')
        throw new RelayProtocolError('malformed', 'Invalid relay response')
      }
      if (now < 60_000) throw new BandwidthWaitError(60_000, new Error('Busy'))
      return base
    })
    const outcome = await recovery.race(signal, connect, close).catch((failure: unknown) => failure)
    expect(isTerminalRecoveryFailure(outcome)).toBe(false)
    expect(recovery.nextRetry()).toBeUndefined()

    now = 500
    const nextFailure = await recovery.race(signal, connect, close).catch((failure: unknown) => failure)
    expect(isTerminalRecoveryFailure(nextFailure)).toBe(false)
    expect(recovery.nextRetry()).toEqual({ retryAt: 60_000, reason: 'bandwidth' })
    expect(connect.mock.calls.map(([base]) => base)).toEqual(['official', 'independent', 'independent'])

    now = 60_000
    await expect(recovery.race(signal, connect, close)).resolves.toBe('official')
    expect(connect.mock.calls.map(([base]) => base)).toEqual(['official', 'independent', 'independent', 'official'])
  })

  it('keeps alternative relays retryable after a denial and a bandwidth wait', async () => {
    const recovery = new RelayRecovery(['one', 'two'], { now: () => 0 })
    const failure: unknown = await recovery.race(new AbortController().signal, async base => {
      if (base === 'one') throw new RelayReceiverError('Access denied', { relayError: {
        code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0,
      } })
      throw new BandwidthWaitError(5_000, new Error('Busy'))
    }, async () => undefined).catch((cause: unknown) => cause)
    expect(isRelayAccessDenied(failure)).toBe(false)
    expect(isTerminalRecoveryFailure(failure)).toBe(false)
    expect(recovery.nextRetry()).toEqual({ retryAt: 5_000, reason: 'bandwidth' })
    const connect = vi.fn(async () => 'unexpected')
    const waiting = await recovery.race(new AbortController().signal, connect, async () => undefined)
      .catch((error: unknown) => error)
    expect(connect).not.toHaveBeenCalled()
    expect(recoveryDecision(waiting).kind).toBe('retry')
  })

  it('allows a failed endpoint without delaying a healthy one and bounds configuration fanout', async () => {
    expect(receiverRelayBases([' first ', 'first', 'second'])).toEqual(['first', 'second'])
    expect(() => receiverRelayBases([])).toThrow(RangeError)
    expect(() => receiverRelayBases(Array.from({ length: 9 }, (_, index) => String(index)))).toThrow(RangeError)
    await expect(firstUsableRelay(['bad', 'good'], new AbortController().signal,
      async (endpoint) => {
        if (endpoint === 'bad') throw new Error('unavailable')
        return endpoint
      },
      async () => undefined)).resolves.toBe('good')
  })

  it('retries transient candidate expansion failures without locking subsequent rounds', async () => {
    const seenOptions: boolean[] = []
    let attempt = 0
    const source = new RelayCandidates([], async (emit, options) => {
      seenOptions.push(Boolean(options.explicit))
      attempt += 1
      if (attempt === 1) throw new Error('offline')
      if (attempt === 2) throw new Error('Network refresh is in backoff')
      emit(['resolved'])
      return 'complete'
    })
    await expect(firstUsableRelay(source, new AbortController().signal, async endpoint => endpoint, async () => undefined))
      .rejects.toThrow('offline')
    await expect(firstUsableRelay(source, new AbortController().signal, async endpoint => endpoint, async () => undefined))
      .rejects.toThrow('backoff')
    await expect(firstUsableRelay(source, new AbortController().signal, async endpoint => endpoint, async () => undefined,
      { expansion: { explicit: true } })).resolves.toBe('resolved')
    await expect(source.all({ explicit: true })).resolves.toEqual(['resolved'])
    expect(attempt).toBe(3)
    expect(seenOptions).toEqual([true, false, true])
  })

  it('keeps recovery retryable until unresolved aliases complete and terminates once every route rejects', async () => {
    let attempt = 0
    const source = new RelayCandidates(['known'], async (emit, options) => {
      attempt += 1
      if (attempt === 1) throw new Error('directory offline')
      if (!options.explicit) return 'incomplete'
      emit(['resolved'])
      return 'complete'
    })
    const recovery = new RelayRecovery(source, { now: () => 0 })
    const signal = new AbortController().signal
    const close = async () => undefined
    const stopped = () => new RelayReceiverError('share stopped', {
      relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 },
    })
    const connect = vi.fn(async (base: string) => {
      if (base === 'known') throw stopped()
      throw stopped()
    })

    const firstFailure = await recovery.race(signal, connect, close).catch((error: unknown) => error)
    expect(source.complete).toBe(false)
    expect(recovery.selection?.discovery).toBe('failed')
    expect(recoveryDecision(firstFailure).kind).toBe('retry')

    const secondFailure = await recovery.race(signal, connect, close).catch((error: unknown) => error)
    expect(isTerminalRecoveryFailure(secondFailure)).toBe(false)
    expect(recovery.selection?.discovery).toBe('incomplete')
    expect(secondFailure).toBeInstanceOf(Error)
    expect((secondFailure as Error).message).toContain('not yet resolved')
    expect(connect).toHaveBeenCalledTimes(1)

    const finalFailure = await recovery.race(signal, connect, close, 'retry').catch((error: unknown) => error)
    expect(source.complete).toBe(true)
    expect(recovery.selection?.discovery).toBeUndefined()
    expect(isTerminalRecoveryFailure(finalFailure)).toBe(true)
    expect(recoveryDecision(finalFailure)).toEqual({ kind: 'ended', evidence: 'all-relays-stopped' })
    expect(connect.mock.calls.map(([base]) => base)).toEqual(['known', 'known', 'resolved'])

    const rejectedOneShot = new RelayCandidates(['known'], Promise.reject(new Error('one-shot failed')))
    const oneShotRecovery = new RelayRecovery(rejectedOneShot, { now: () => 0 })
    const oneShotFailure = await oneShotRecovery.race(signal, async () => { throw stopped() }, close)
      .catch((error: unknown) => error)
    expect(rejectedOneShot.complete).toBe(false)
    expect(isTerminalRecoveryFailure(oneShotFailure)).toBe(false)
  })

  it('distinguishes directory-only failures from unknown local failures', async () => {
    const source = new RelayCandidates([], async () => { throw new Error('directory offline') })
    const failure = await new RelayRecovery(source).race(new AbortController().signal, async () => 'ok', async () => {})
      .catch((error: unknown) => error)
    expect(recoveryDecision(failure).kind).toBe('retry')
  })

  it.each([
    { scenario: 'last-route-stopped', expected: ['b', 'c', 'a'], release: 'stop_recheck' },
    { scenario: 'last-route-denied', expected: ['b', 'c', 'a'], release: 'stop_recheck' },
    { scenario: 'probe-due', expected: ['a', 'b', 'c'], release: 'stop_probe_due' },
    { scenario: 'connected', expected: ['a', 'b'], release: 'stop_cleared_on_connect' },
  ])('rechecks a partial stop after $scenario', async ({ scenario, expected, release }) => {
    let now = 0
    const events: RelayEligibilityTraceEvent[] = []
    const recovery = new RelayRecovery(['a', 'b', 'c'], { now: () => now }, {
      shareId: 'share',
      source: { current: event => {
        if (event.eventName === 'relay_eligibility' && event.relayIdentity === 'a') events.push(event)
      } },
    })
    const signal = new AbortController().signal
    const close = async () => undefined
    const refused = (code: RelayErrorCode) =>
      new RelayReceiverError('relay rejected', { relayError: { code, retryAfterMilliseconds: 0 } })
    // Keep an unrelated denial out of the race only when exercising a successful generation.
    if (scenario === 'connected') recovery.recordFailure('c', refused(RELAY_ERROR.accessDenied))
    const initial = await recovery.race(signal, async base => {
      throw refused(base === 'a' ? RELAY_ERROR.stopped : RELAY_ERROR.notFound)
    }, close).catch((error: unknown) => error)
    expect(recoveryDecision(initial).kind).toBe('retry')
    expect(recovery.waitContext).toEqual({ relayReport: 'partial-stop' })
    if (scenario === 'connected') {
      await expect(recovery.race(signal, async base => base, close)).resolves.toBe('b')
    } else if (scenario === 'probe-due') {
      now += 10 * 60 * 1_000
    }
    if (scenario === 'connected' || scenario === 'probe-due') expect(recovery.waitContext).toEqual({})
    const connect = vi.fn(async (base: string) => {
      if (base === 'a') return 'recovered'
      if (scenario === 'last-route-denied') throw refused(RELAY_ERROR.accessDenied)
      throw refused(scenario === 'probe-due' ? RELAY_ERROR.notFound : RELAY_ERROR.stopped)
    })
    await expect(recovery.race(signal, connect, close)).resolves.toBe('recovered')
    expect(connect.mock.calls.map(([base]) => base)).toEqual(expected)
    expect(events.map(event => event.transition)).toEqual(['stop_cached', release])
    expect(recovery.waitContext).toEqual({})
  })

  it('does not combine a concurrent endpoint report with the current race to end a share', async () => {
    const recovery = new RelayRecovery(['a', 'b'])
    const stopped = new RelayReceiverError('stopped', {
      relayError: { code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 },
    })
    const failure = await recovery.race(new AbortController().signal, async base => {
      if (base === 'a') {
        recovery.recordFailure(base, stopped)
        throw new RelayReceiverError('missing', {
          relayError: { code: RELAY_ERROR.notFound, retryAfterMilliseconds: 0 },
        })
      }
      throw stopped
    }, async () => undefined).catch((error: unknown) => error)
    expect(recoveryDecision(failure).kind).toBe('retry')
    expect(isShareRecoveryFailure(failure)).toBe(false)
  })

  it('refreshes stops on manual retry while respecting cooldowns and admission denials', async () => {
    const recovery = new RelayRecovery(['stopped', 'cooling', 'denied', 'missing'], { now: () => 0 }, {
      shareId: 'share', source: { current: () => { throw new Error('trace unavailable') } },
    })
    const signal = new AbortController().signal
    const close = async () => undefined
    const reply = (code: RelayErrorCode, retryAfterMilliseconds = 0) =>
      new RelayReceiverError('reply', { relayError: { code, retryAfterMilliseconds } })
    recovery.recordFailure('stopped', reply(RELAY_ERROR.stopped))
    recovery.recordFailure('cooling', reply(RELAY_ERROR.admission, 5_000))
    recovery.recordFailure('denied', reply(RELAY_ERROR.accessDenied))
    const dial = vi.fn(async (base: string) => {
      if (base === 'stopped') return base
      throw reply(RELAY_ERROR.notFound)
    })
    await expect(recovery.race(signal, dial, close, 'continue')).rejects.toBeInstanceOf(RelayEndpointFailure)
    expect(dial.mock.calls.map(([base]) => base)).toEqual(['missing'])
    await expect(recovery.race(signal, dial, close, 'retry')).resolves.toBe('stopped')
    expect(dial.mock.calls.map(([base]) => base)).toEqual(['missing', 'stopped', 'missing'])
  })

  it('does not claim all relays are restricted while candidate expansion is incomplete', async () => {
    let resolveAlias = false
    const source = new RelayCandidates(['official-a'], async (emit) => {
      if (!resolveAlias) return 'incomplete'
      emit(['official-b'])
      return 'complete'
    })
    const recovery = new RelayRecovery(source, { now: () => 0 })
    const signal = new AbortController().signal
    const close = async () => undefined
    const connect = vi.fn<(base: string) => Promise<string>>(async () => { throw new RelayReceiverError('Access denied', { relayError: {
        code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0,
      } }) })

    const partialFailure = await recovery.race(signal, connect, close).catch((error: unknown) => error)
    expect(source.complete).toBe(false)
    expect(isRelayAccessDenied(partialFailure)).toBe(false)
    expect(isTerminalRecoveryFailure(partialFailure)).toBe(false)
    expect(recovery.nextRetry()).toBeUndefined()

    resolveAlias = true
    const fullFailure = await recovery.race(signal, connect, close).catch((error: unknown) => error)
    expect(source.complete).toBe(true)
    expect(isRelayAccessDenied(fullFailure)).toBe(true)
    expect(isTerminalRecoveryFailure(fullFailure)).toBe(true)
    expect(recovery.nextRetry()).toBeUndefined()
    expect(connect.mock.calls.map(([base]) => base)).toEqual(['official-a', 'official-b'])
  })

  it('strips relay query credentials from RelayEndpointFailure while preserving relay identity', () => {
    const privateFailure = new RelayEndpointFailure(
      'https://relay.example/base?token=admission-secret-123',
      new Error('dial failed'),
    )
    expect(privateFailure.relayIdentity).toBe('wss://relay.example/base/v2/ws')
    expect(privateFailure.message).toBe('Relay endpoint wss://relay.example/base/v2/ws failed')
    expect(privateFailure.message).not.toContain('admission-secret-123')

    const malformedFailure = new RelayEndpointFailure(
      'https://user:pass@relay.example/base?token=secret#frag',
      new Error('bad url'),
    )
    expect(malformedFailure.relayIdentity).toBe('https://relay.example/base')
    expect(malformedFailure.message).not.toContain('pass')
    expect(malformedFailure.message).not.toContain('secret')
    expect(malformedFailure.message).not.toContain('frag')
  })
})
