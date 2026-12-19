import { describe, expect, it } from 'vitest'
import { SenderObjectError } from '../../src/crypto/sender-object'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { RELAY_ERROR, RelayProtocolError, type RelayErrorCode } from '../../src/transport/relay/protocol'
import { CborError } from '../../src/protocol/cbor'
import { CatalogProtocolError } from '../../src/catalog/root-preload'
import { TranscriptError } from '../../src/session/transcript'
import { EnvelopeError } from '../../src/session/envelope'
import { OperationRetryError, SenderStoppedError, SessionRuntimeError } from '../../src/session/runtime-types'
import { BlockLaneAttemptsError } from '../../src/content/broker'
import { BlockInactivityTimeoutError } from '../../src/content/scheduling/block-response-wait'
import { BandwidthWaitError } from '../../src/contracts/capacity'
import {
  StaleShareInstanceError,
  earliestRecoveryRetry,
  isDescriptorAuthenticationFailure,
  isLaneRecoveryFailure,
  isShareRecoveryFailure,
  isTerminalRecoveryFailure,
  latestRecoveryRetry,
  recoveryRetry,
  stalledBlockLanes,
} from '../../src/receiver/recovery-failure'
import { planRecoveryWait } from '../../src/receiver/recovery-wait'
import { interruptedOutput } from '../../src/transfer/fault'
import { RelayEndpointFailure } from '../../src/receiver/relay-selection/race'

function relayFailure(code: RelayErrorCode, retryAfterMilliseconds = 0) {
  return new RelayReceiverError('Relay rejection', { relayError: { code, retryAfterMilliseconds } })
}

describe('receiver failure scope', () => {
  it('keeps NotFound and admission transient while remembering an endpoint stop', () => {
    const transient = relayFailure(RELAY_ERROR.notFound)
    const stopped = new RelayEndpointFailure('stopped-relay', relayFailure(RELAY_ERROR.stopped))
    expect(isTerminalRecoveryFailure(transient)).toBe(false)
    expect(isTerminalRecoveryFailure(relayFailure(RELAY_ERROR.admission))).toBe(false)
    expect(isTerminalRecoveryFailure(stopped)).toBe(true)
    expect(isShareRecoveryFailure(stopped)).toBe(false)
    expect(isTerminalRecoveryFailure(new AggregateError([stopped, transient]))).toBe(false)
    expect(isTerminalRecoveryFailure(new AggregateError([stopped, stopped]))).toBe(true)
  })

  it('distinguishes a confirmed stop from a session conflict in nested relay races', () => {
    const stopped = new RelayEndpointFailure('a', relayFailure(RELAY_ERROR.stopped))
    const missing = new RelayEndpointFailure('b', relayFailure(RELAY_ERROR.notFound))
    const mixed = new AggregateError([stopped, new AggregateError([missing, stopped])])
    for (const retry of [
      mixed, new BlockLaneAttemptsError([mixed]),
      new AggregateError([stopped, new RelayEndpointFailure('b', new Error('offline'))]),
      new AggregateError([stopped, new DOMException('timeout', 'TimeoutError')]),
    ]) {
      expect(isTerminalRecoveryFailure(retry)).toBe(false)
      expect(interruptedOutput(retry, () => false)).toEqual({ action: 'retain', reason: 'transient' })
    }
    const confirmed = new AggregateError([mixed, new SenderStoppedError()])
    const conflict = new BlockLaneAttemptsError([mixed, new StaleShareInstanceError('different instance')])
    expect(isTerminalRecoveryFailure(confirmed)).toBe(true)
    expect(isTerminalRecoveryFailure(conflict)).toBe(true)
    expect(interruptedOutput(confirmed, () => true)).toEqual({ action: 'retire', reason: 'sender-stopped' })
    expect(interruptedOutput(conflict, () => true)).toEqual({ action: 'retain', reason: 'share-replaced' })
    expect(interruptedOutput(new AggregateError([mixed, new Error('disk full')]), () => true)).toBeUndefined()
    expect(interruptedOutput(new AggregateError([]), () => true)).toBeUndefined()
  })

  it('preserves bytes when all routes are rejected without confirming a share end', () => {
    const stopped = new RelayEndpointFailure('a', relayFailure(RELAY_ERROR.stopped))
    const denied = relayFailure(RELAY_ERROR.accessDenied)
    const malformed = new RelayProtocolError('malformed', 'Invalid relay frame')
    for (const failure of [
      stopped, new AggregateError([stopped, new AggregateError([stopped])]),
      denied, new AggregateError([stopped, denied]),
      new AggregateError([stopped, new RelayEndpointFailure('b', malformed)]),
    ]) {
      expect(isTerminalRecoveryFailure(failure)).toBe(true)
      expect(interruptedOutput(failure, () => true)).toEqual({ action: 'retain', reason: 'refused' })
      expect(interruptedOutput(failure, () => false)).toEqual({ action: 'empty', reason: 'refused' })
    }
    expect(interruptedOutput(malformed, () => true)).toBeUndefined()
    expect(interruptedOutput(new SessionRuntimeError('session', 'failed'), () => true)).toBeUndefined()
  })

  it.each([
    new RelayProtocolError('malformed', 'Invalid relay frame'),
    new SenderObjectError('signature', 'Invalid signature'),
    new CborError('Invalid descriptor encoding'),
    new CatalogProtocolError('Colliding sibling names'),
    new TranscriptError('Invalid ServerHello'),
    new EnvelopeError('Invalid admission envelope'),
  ])('isolates $name to the rejected endpoint', failure => {
    const invalid = new RelayEndpointFailure('invalid-relay', failure)
    expect(isTerminalRecoveryFailure(invalid)).toBe(true)
    expect(isShareRecoveryFailure(invalid)).toBe(false)
    const mixed = new AggregateError([relayFailure(RELAY_ERROR.notFound), invalid])
    expect(isTerminalRecoveryFailure(mixed)).toBe(false)
    expect(isShareRecoveryFailure(mixed)).toBe(false)
    expect(isTerminalRecoveryFailure(new AggregateError([invalid, invalid]))).toBe(true)
  })

  it.each([
    new StaleShareInstanceError('Authenticated descriptor changed'),
    new SessionRuntimeError('session', 'Established session failed'),
  ])('preserves $name authority through mixed relay outcomes', failure => {
    const mixed = new AggregateError([relayFailure(RELAY_ERROR.notFound),
      new RelayEndpointFailure('conflicting-relay', failure)])
    expect(isTerminalRecoveryFailure(mixed)).toBe(true)
    expect(isShareRecoveryFailure(mixed)).toBe(true)
    expect(isShareRecoveryFailure(new Error('Output storage is full'))).toBe(false)
  })

  it('keeps endpoint-scoped hints out of the connection-wide retry deadline', () => {
    const scoped = new RelayEndpointFailure('relay-a', relayFailure(RELAY_ERROR.starting, 900))
    expect(recoveryRetry(scoped, 10)).toBeUndefined()
    expect(recoveryRetry(new AggregateError([scoped, relayFailure(RELAY_ERROR.admission, 100)]), 10)).toEqual({
      retryAt: 110, reason: 'server',
    })
  })

  it('distinguishes share-not-ready polling hints from relay service cooldowns', () => {
    expect(recoveryRetry(relayFailure(RELAY_ERROR.starting, 250), 10)).toEqual({
      retryAt: 260, reason: 'share_not_ready',
    })
    expect(recoveryRetry(relayFailure(RELAY_ERROR.admission, 250), 10)).toEqual({
      retryAt: 260, reason: 'server',
    })
    expect(recoveryRetry(relayFailure(RELAY_ERROR.accessUnavailable, 1_000), 10)).toEqual({
      retryAt: 1_010, reason: 'server',
    })
    const shareRetry = { retryAt: 260, reason: 'share_not_ready' as const }
    const serverRetry = { retryAt: 260, reason: 'server' as const }
    const bandwidthRetry = recoveryRetry(new BandwidthWaitError(250, new Error('busy')), 10)!
    expect(latestRecoveryRetry(shareRetry, serverRetry)).toEqual(serverRetry)
    expect(latestRecoveryRetry(serverRetry, shareRetry)).toEqual(serverRetry)
    expect(latestRecoveryRetry(serverRetry, bandwidthRetry)).toEqual(bandwidthRetry)
    expect(earliestRecoveryRetry(serverRetry, shareRetry)).toEqual(shareRetry)
    expect(earliestRecoveryRetry(shareRetry, serverRetry)).toEqual(shareRetry)
    expect(planRecoveryWait(10, 0, 5_000, { automatic: shareRetry, manual: shareRetry })).toEqual({
      retryAt: 5_010, shareFloorAt: 260,
    })
    expect(planRecoveryWait(10, 100, 5_000, { automatic: shareRetry, manual: shareRetry })).toEqual({
      retryAt: 5_010, mandatory: { milliseconds: 100, reason: 'capacity' }, shareFloorAt: 260,
    })
    expect(planRecoveryWait(10, 0, 5_000, { automatic: serverRetry, manual: serverRetry })).toEqual({
      retryAt: 5_010, mandatory: { milliseconds: 250, reason: 'server' },
    })
  })

  it('preserves distinct lane epochs while deduplicating exact stalled lane identities', () => {
    const combined = new BlockLaneAttemptsError([
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0, { lane: { laneId: 7, laneEpoch: 1 } }),
      new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 7, laneEpoch: 1 } }),
      new BlockInactivityTimeoutError('receiving_fragments', 15_000, 0, { lane: { laneId: 7, laneEpoch: 2 } }),
      new BlockInactivityTimeoutError('awaiting_first_fragment', 15_000, 0),
    ])
    expect(stalledBlockLanes(combined)).toEqual([
      { laneId: 7, laneEpoch: 1 },
      { laneId: 7, laneEpoch: 2 },
    ])
  })

  it('keeps OperationRetryError distinct from lane faults while preserving recoverability', () => {
    const retry = new OperationRetryError()
    expect(retry).not.toBeInstanceOf(SessionRuntimeError)
    expect(isLaneRecoveryFailure(retry)).toBe(true)
    expect(interruptedOutput(retry, () => false)).toEqual({ action: 'retain', reason: 'transient' })
    expect(isTerminalRecoveryFailure(retry)).toBe(false)
    expect(isShareRecoveryFailure(retry)).toBe(false)
  })

  it('requires every failed endpoint to fail descriptor authentication', () => {
    const auth = new SenderObjectError('authentication', 'descriptor ciphertext is invalid')
    const relayA = new RelayEndpointFailure('relay-a', auth)
    const relayB = new RelayEndpointFailure('relay-b', auth)
    expect(isDescriptorAuthenticationFailure(auth)).toBe(true)
    expect(isDescriptorAuthenticationFailure(relayA)).toBe(true)
    expect(isDescriptorAuthenticationFailure(new AggregateError([relayA, relayB]))).toBe(true)
    expect(isDescriptorAuthenticationFailure(new AggregateError([]))).toBe(false)
    expect(isDescriptorAuthenticationFailure(new SenderObjectError('malformed', 'truncated'))).toBe(false)
    expect(isDescriptorAuthenticationFailure(new SenderObjectError('signature', 'invalid sig'))).toBe(false)
    expect(isDescriptorAuthenticationFailure(new AggregateError([relayA, relayFailure(RELAY_ERROR.accessDenied)]))).toBe(false)
    expect(isDescriptorAuthenticationFailure(new AggregateError([relayA, new Error('offline')]))).toBe(false)
  })
})
