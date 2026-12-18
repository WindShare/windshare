import { BandwidthWaitError } from '../contracts/capacity'
import { RelayEndpointFailure } from './relay-selection/race'
import { BlockLaneAttemptsError } from '../content/broker'
import { BlockInactivityTimeoutError } from '../content/scheduling/block-response-wait'
import { RevisionCapacityBusyError, requiresRevisionLeaseReplacement } from '../content/session-services'
import { GenerationRecoveryExhaustedError } from './generation-recovery'
import {
  OperationRetryError, type SessionLaneIdentity, SenderStoppedError, SessionHandshakeTimeoutError, SessionRuntimeError,
} from '../session/runtime-types'
import { RelayHeartbeatError } from '../transport/relay/heartbeat'
import { WebRTCChannelClosedError, WebRTCRemoteClosedError, WebRTCTransportError } from '../transport/webrtc/errors'
import { RelayReceiverError } from '../transport/relay/receiver'
import { RELAY_ERROR, RelayProtocolError, type RelayErrorCode } from '../transport/relay/protocol'
import { SenderObjectError } from '../crypto/sender-object'
import { ProtocolViolationError } from '../protocol/error'
import { TranscriptError } from '../session/transcript'
import { EnvelopeError } from '../session/envelope'

export class StaleShareInstanceError extends Error {
  constructor(message: string) {
    super(message)
    this.name = 'StaleShareInstanceError'
  }
}

export class RelayDiscoveryPendingError extends Error {
  constructor(cause?: unknown) {
    super('Some relay aliases are not yet resolved', { cause })
    this.name = 'RelayDiscoveryPendingError'
  }
}

/** Only the candidate owner can attest to complete coverage in one race.
 * An arbitrary aggregate may repeat one endpoint or omit unresolved aliases. */
export class AllRelaysStoppedError extends AggregateError {
  constructor(reports: readonly RelayEndpointFailure[]) {
    super(reports, 'All relay endpoints reported this share stopped')
    this.name = 'AllRelaysStoppedError'
  }
}

type ShareFailure = 'sender-stopped' | 'all-relays-stopped' | 'share-replaced' | 'session-failed'
export type RelayRejection = 'relay-stopped' | 'access-denied' | 'rejected' | 'invalid-data'
export type RecoveryDisposition = ShareFailure | RelayRejection | 'retry' | 'unclassified'

const MAX_RECOVERY_DEPTH = 8

export function isRelayRejection(reason: RecoveryDisposition): reason is RelayRejection {
  return reason === 'relay-stopped' || reason === 'access-denied' || reason === 'rejected' || reason === 'invalid-data'
}

export function isShareWide(reason: RecoveryDisposition): reason is ShareFailure {
  return reason === 'sender-stopped' || reason === 'all-relays-stopped' || reason === 'share-replaced' || reason === 'session-failed'
}

function combineFailures(reasons: readonly RecoveryDisposition[]): RecoveryDisposition {
  // Authenticated decisions apply across routes. One endpoint rejection can
  // only retire that endpoint, even when discovery nests several races.
  if (reasons.includes('share-replaced')) return 'share-replaced'
  if (reasons.includes('sender-stopped')) return 'sender-stopped'
  if (reasons.includes('all-relays-stopped')) return 'all-relays-stopped'
  if (reasons.includes('session-failed')) return 'session-failed'
  if (reasons.length === 0 || reasons.includes('unclassified')) return 'unclassified'
  if (reasons.includes('retry')) return 'retry'
  if (reasons.includes('invalid-data')) return 'invalid-data'
  if (reasons.every(reason => reason === 'relay-stopped')) return 'relay-stopped'
  if (reasons.every(reason => reason === 'access-denied')) return 'access-denied'
  return 'rejected'
}

const RETRYABLE_RELAY_CODES: ReadonlySet<RelayErrorCode> = new Set([
  RELAY_ERROR.notFound, RELAY_ERROR.starting, RELAY_ERROR.admission,
  RELAY_ERROR.accessUnavailable, RELAY_ERROR.challengeExpired,
])

function isTransientInterruption(error: unknown): boolean {
  return isLaneRecoveryFailure(error) ||
    error instanceof RevisionCapacityBusyError || requiresRevisionLeaseReplacement(error) ||
    (error instanceof DOMException && error.name === 'TimeoutError') ||
    error instanceof RelayHeartbeatError ||
    error instanceof SessionHandshakeTimeoutError ||
    error instanceof GenerationRecoveryExhaustedError ||
    error instanceof RelayCooldownError ||
    error instanceof RelayDiscoveryPendingError ||
    error instanceof WebRTCTransportError ||
    error instanceof WebRTCRemoteClosedError ||
    error instanceof WebRTCChannelClosedError
}

function relayDisposition(code: RelayErrorCode | undefined): RecoveryDisposition {
  if (code === RELAY_ERROR.stopped) return 'relay-stopped'
  if (code === RELAY_ERROR.accessDenied) return 'access-denied'
  return code === undefined || RETRYABLE_RELAY_CODES.has(code) ? 'retry' : 'rejected'
}

/** Unknown failures can be retried during connection setup. Outside a relay
 * attempt they may belong to local storage and must retain their own policy. */
export function recoveryDisposition(error: unknown): RecoveryDisposition {
  return inspectFailure(error, 0)
}

function endpointDisposition(cause: RecoveryDisposition): RecoveryDisposition {
  // Malformed data can retire a route during admission. Outside an endpoint
  // attempt it may invalidate the transfer itself.
  if (cause === 'invalid-data') return 'rejected'
  return cause === 'unclassified' ? 'retry' : cause
}

function inspectFailure(error: unknown, depth: number): RecoveryDisposition {
  if (depth >= MAX_RECOVERY_DEPTH) return 'unclassified'
  if (error instanceof AllRelaysStoppedError) return 'all-relays-stopped'
  if (error instanceof RelayEndpointFailure) return endpointDisposition(inspectFailure(error.cause, depth + 1))
  if (error instanceof AggregateError) {
    const result = combineFailures(error.errors.map(cause => inspectFailure(cause, depth + 1)))
    // Exhausting block lanes is itself a transport interruption, even when
    // the individual channels closed without a typed cause.
    return result === 'unclassified' && error instanceof BlockLaneAttemptsError ? 'retry' : result
  }
  if (error instanceof SenderStoppedError) return 'sender-stopped'
  if (error instanceof StaleShareInstanceError) return 'share-replaced'
  if (isSessionFailure(error)) return 'session-failed'
  if (isRejectedRelayData(error)) return 'invalid-data'
  if (error instanceof RelayReceiverError) return relayDisposition(error.relayError?.code)
  return isTransientInterruption(error) ? 'retry' : 'unclassified'
}

export function confirmedShareEnd(error: unknown): 'share-replaced' | 'share-stopped' | null {
  const reason = recoveryDisposition(error)
  if (reason === 'share-replaced') return reason
  return reason === 'sender-stopped' || reason === 'all-relays-stopped' ? 'share-stopped' : null
}

export function isRelayAccessDenied(error: unknown): boolean {
  return recoveryDisposition(error) === 'access-denied'
}

/**
 * Reports that every resolved relay rejected an unproven initial join at
 * descriptor AEAD authentication. Once any descriptor authenticates during
 * initial join, subsequent AEAD failures stay ordinary open/session errors.
 */
export class InitialDescriptorAuthenticationError extends Error {
  constructor(cause: unknown) {
    super('All relay endpoints rejected initial descriptor authentication', { cause })
    this.name = 'InitialDescriptorAuthenticationError'
  }
}

export function isDescriptorAuthenticationFailure(error: unknown): boolean {
  if (error instanceof RelayEndpointFailure) return isDescriptorAuthenticationFailure(error.cause)
  if (error instanceof AggregateError) {
    return error.errors.length > 0 && error.errors.every(isDescriptorAuthenticationFailure)
  }
  return error instanceof SenderObjectError && error.kind === 'authentication'
}

export function isTerminalRecoveryFailure(error: unknown): boolean {
  const reason = recoveryDisposition(error)
  return isShareWide(reason) || isRelayRejection(reason)
}

export function isShareRecoveryFailure(error: unknown): boolean {
  return isShareWide(recoveryDisposition(error))
}

function isRejectedRelayData(error: unknown): boolean {
  return error instanceof SenderObjectError || error instanceof ProtocolViolationError ||
    error instanceof TranscriptError || error instanceof EnvelopeError ||
    error instanceof RelayProtocolError
}

export function recoveryBandwidthWait(error: unknown, depth = 0): number {
  if (depth >= MAX_RECOVERY_DEPTH) return 0
  if (error instanceof BandwidthWaitError) return error.retryAfterMilliseconds
  if (error instanceof AggregateError) return Math.max(0, ...error.errors.map(cause => recoveryBandwidthWait(cause, depth + 1)))
  return error instanceof Error ? recoveryBandwidthWait(error.cause, depth + 1) : 0
}

export type RecoveryRetryReason = 'bandwidth' | 'server' | 'share_not_ready'

export interface RecoveryRetry {
  readonly retryAt: number
  readonly reason: RecoveryRetryReason
}

const RETRY_REASON_PRIORITY: Readonly<Record<RecoveryRetryReason, number>> = Object.freeze({
  share_not_ready: 0,
  server: 1,
  bandwidth: 2,
})

export class RelayCooldownError extends Error {
  readonly retry: RecoveryRetry

  constructor(retry: RecoveryRetry, cause?: unknown) {
    super('Relay cooldown is still active', { cause })
    this.name = 'RelayCooldownError'
    this.retry = retry
  }
}

export function latestRecoveryRetry(first: RecoveryRetry | undefined, second: RecoveryRetry | undefined): RecoveryRetry | undefined {
  if (first === undefined) return second
  if (second === undefined) return first
  if (second.retryAt !== first.retryAt) return second.retryAt > first.retryAt ? second : first
  return RETRY_REASON_PRIORITY[second.reason] > RETRY_REASON_PRIORITY[first.reason] ? second : first
}

export function earliestRecoveryRetry(first: RecoveryRetry | undefined, second: RecoveryRetry | undefined): RecoveryRetry | undefined {
  if (first === undefined) return second
  if (second === undefined) return first
  if (second.retryAt !== first.retryAt) return second.retryAt < first.retryAt ? second : first
  return RETRY_REASON_PRIORITY[second.reason] < RETRY_REASON_PRIORITY[first.reason] ? second : first
}

function relayRetryReason(code: RelayErrorCode): 'server' | 'share_not_ready' {
  // Code 9 (`starting`) covers both initial publication and a detached sender
  // in grace: its RetryAfter paces polling rather than signalling a relay outage.
  return code === RELAY_ERROR.starting ? 'share_not_ready' : 'server'
}

export function recoveryRetry(error: unknown, now: number, depth = 0): RecoveryRetry | undefined {
  // A relay race delegates endpoint-scoped waits to the owner of its candidates.
  if (depth >= MAX_RECOVERY_DEPTH || error instanceof RelayEndpointFailure) return undefined
  if (error instanceof RelayCooldownError) return error.retry
  if (error instanceof BandwidthWaitError) return { retryAt: now + error.retryAfterMilliseconds, reason: 'bandwidth' }
  if (error instanceof AggregateError) {
    return error.errors.reduce<RecoveryRetry | undefined>(
      (latest, cause: unknown) => latestRecoveryRetry(latest, recoveryRetry(cause, now, depth + 1)), undefined)
  }
  if (!(error instanceof Error)) return undefined
  const relayError = error instanceof RelayReceiverError ? error.relayError : undefined
  const milliseconds = relayError?.retryAfterMilliseconds ?? 0
  return latestRecoveryRetry(
    milliseconds > 0 && relayError !== undefined
      ? { retryAt: now + milliseconds, reason: relayRetryReason(relayError.code) }
      : undefined,
    recoveryRetry(error.cause, now, depth + 1),
  )
}

export interface RecoveryWaitPlan {
  readonly retryAt: number
  readonly mandatory?: Readonly<{
    readonly milliseconds: number
    readonly reason: 'capacity' | 'server' | 'bandwidth'
  }>
  readonly shareFloorAt?: number
}

export function planRecoveryWait(
  now: number,
  capacityDelay: number,
  backoff: number,
  retry: RecoveryRetry | undefined,
): RecoveryWaitPlan {
  const retryDelay = Math.max(0, (retry?.retryAt ?? now) - now)
  // Share-not-ready polling hints still pace reconnects, but are not relay
  // outages and must not flash the service-cooldown banner.
  const serviceReason = retry?.reason === 'bandwidth' || retry?.reason === 'server' ? retry.reason : undefined
  const serviceDelay = serviceReason === undefined ? 0 : retryDelay
  const mandatoryMilliseconds = Math.max(capacityDelay, serviceDelay)
  const retryAt = now + Math.max(capacityDelay, retryDelay, backoff)
  const mandatoryReason = serviceDelay >= capacityDelay && serviceReason !== undefined ? serviceReason : 'capacity'
  return Object.freeze({
    retryAt,
    ...(mandatoryMilliseconds > 0
      ? { mandatory: Object.freeze({ milliseconds: mandatoryMilliseconds, reason: mandatoryReason }) }
      : {}),
    ...(retry?.reason === 'share_not_ready' && retryDelay > 0 ? { shareFloorAt: retry.retryAt } : {}),
  })
}

export function isLaneRecoveryFailure(error: unknown): boolean {
  return error instanceof BandwidthWaitError || error instanceof OperationRetryError ||
    error instanceof BlockLaneAttemptsError ||
    (error instanceof SessionRuntimeError && error.scope === 'lane')
}

export function hasBlockInactivityTimeout(error: unknown, depth = 0): boolean {
  if (depth >= MAX_RECOVERY_DEPTH) return false
  if (error instanceof BlockInactivityTimeoutError) return true
  if (error instanceof BlockLaneAttemptsError || error instanceof AggregateError) {
    return error.errors.some(cause => hasBlockInactivityTimeout(cause, depth + 1))
  }
  return false
}

export function stalledBlockLanes(error: unknown): readonly SessionLaneIdentity[] {
  const lanes = new Map<string, SessionLaneIdentity>()
  collectStalledLanes(error, lanes, 0)
  return Object.freeze([...lanes.values()])
}

function collectStalledLanes(error: unknown, lanes: Map<string, SessionLaneIdentity>, depth: number): void {
  if (depth >= MAX_RECOVERY_DEPTH) return
  if (error instanceof BlockInactivityTimeoutError) {
    if (error.lane !== undefined) {
      const key = `${error.lane.laneId}:${error.lane.laneEpoch}`
      if (!lanes.has(key)) lanes.set(key, error.lane)
    }
    return
  }
  if (error instanceof BlockLaneAttemptsError || error instanceof AggregateError) {
    for (const cause of error.errors) collectStalledLanes(cause, lanes, depth + 1)
  }
}

export function isSessionFailure(error: unknown): boolean {
  return error instanceof SessionRuntimeError && error.scope === 'session'
}
