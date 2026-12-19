import { describe, expect, it } from 'vitest'
import { ReceiverConnectionState, type ReceiverConnectionSnapshot } from '../../src/receiver/connection-state'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { RelayEndpointFailure } from '../../src/receiver/relay-selection/race'
import { SenderStoppedError } from '../../src/session/runtime-types'
import { StaleShareInstanceError, confirmedShareEnd, isTerminalRecoveryFailure, isRelayAccessDenied } from '../../src/receiver/recovery-failure'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'

describe('receiver connection observations', () => {
  it('distinguishes an active attempt from scheduled recovery without duplicate observations', () => {
    const state = new ReceiverConnectionState()
    const events: ReceiverConnectionSnapshot[] = []
    state.subscribe(snapshot => events.push(snapshot))
    state.reconnecting({ kind: 'connecting' })
    state.reconnecting({ kind: 'connecting' })
    state.reconnecting({ kind: 'waiting', reason: 'capacity', retryAt: 75_000 })
    state.connected()
    expect(events).toEqual([{ kind: 'connected' },
      { kind: 'reconnecting', activity: { kind: 'connecting' } },
      { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'capacity', retryAt: 75_000 } },
      { kind: 'connected' }])
  })

  it('publishes a denial only when every endpoint confirms it', () => {
    const state = new ReceiverConnectionState()
    const snapshots: ReceiverConnectionSnapshot[] = []
    state.subscribe(snapshot => snapshots.push(snapshot))
    const denied = new RelayReceiverError('Access denied', { relayError: {
      code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0,
    } })
    const first = new RelayEndpointFailure('first', denied)
    const all = new AggregateError([first, new RelayEndpointFailure('second', new AggregateError([denied]))])
    for (const error of [denied, first, all]) {
      state.failed(error)
      expect(snapshots.at(-1)).toEqual({ kind: 'unavailable', reason: 'access-denied' })
    }
    for (const error of [new AggregateError([]), new AggregateError([first, new Error('offline')])]) {
      expect(isRelayAccessDenied(error)).toBe(false)
      state.failed(error)
      expect(snapshots.at(-1)).toEqual({ kind: 'unavailable', reason: 'protocol-failed' })
    }
  })

  it('keeps a missing route retryable but accepts authenticated sender termination across routes', () => {
    const route = (code: typeof RELAY_ERROR.stopped | typeof RELAY_ERROR.notFound) =>
      new RelayEndpointFailure('relay', new RelayReceiverError('reply', { relayError: { code, retryAfterMilliseconds: 0 } }))
    const stopped = route(RELAY_ERROR.stopped)
    const missing = route(RELAY_ERROR.notFound)
    const mixed = new AggregateError([stopped, missing])
    expect(confirmedShareEnd(mixed)).toBeNull()
    expect(isTerminalRecoveryFailure(mixed)).toBe(false)
    expect(confirmedShareEnd(new AggregateError([]))).toBeNull()
    expect(confirmedShareEnd(stopped)).toBeNull()
    expect(confirmedShareEnd(new AggregateError([stopped, new AggregateError([stopped])]))).toBeNull()
    expect(confirmedShareEnd(new AggregateError([mixed, new SenderStoppedError()]))).toBe('sender-stopped')
  })

  it('requires authenticated replacement or all stopped endpoints and isolates observers', async () => {
    const state = new ReceiverConnectionState()
    expect(() => state.subscribe(() => { throw new Error('observer failed') })).not.toThrow()
    let latest: ReceiverConnectionSnapshot | undefined
    state.subscribe(snapshot => { latest = snapshot })
    const stopped = new RelayReceiverError('stopped', { relayError: {
      code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0,
    } })
    state.failed(new AggregateError([stopped, new Error('timeout')]))
    expect(latest?.kind).toBe('unavailable')
    const failure = await new RelayRecovery(['first', 'second']).race(new AbortController().signal,
      async () => { throw stopped }, async () => undefined).catch((error: unknown) => error)
    state.failed(failure)
    expect(latest).toEqual({ kind: 'ended', reason: 'all-relays-stopped' })
    state.failed(new StaleShareInstanceError('authenticated share changed'))
    expect(latest).toEqual({ kind: 'ended', reason: 'share-replaced' })
  })
})
