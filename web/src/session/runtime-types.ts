import type { FrameChannel } from '../contracts/channel'
import type { ShareDescriptor } from '../catalog/records'
import type { BlockWaitTrace, ProtocolTraceSource } from './diagnostics'
import type { MessageKind, SessionMessage } from './message'

export const OPERATION_CANCEL_REASON = Object.freeze({
  user: 1,
  superseded: 2,
  outputAbort: 3,
  timeout: 4,
  laneRace: 5,
  admitted: 6,
} as const)

export type OperationCancelReason =
  (typeof OPERATION_CANCEL_REASON)[keyof typeof OPERATION_CANCEL_REASON]

/** Carries cancellation intent through AbortSignal without a dependency on its producer. */
export class OperationCancellationError extends Error {
  readonly protocolReason: OperationCancelReason

  constructor(protocolReason: OperationCancelReason, message: string) {
    super(message)
    this.protocolReason = protocolReason
  }
}

/** Non-failure retirement reason when peer_offer signaling ends after lane admission. */
export class PeerSignalingRetired extends OperationCancellationError {
  constructor(message = 'Peer lane admitted') {
    super(OPERATION_CANCEL_REASON.admitted, message)
    this.name = 'PeerSignalingRetired'
  }
}

export interface OperationCancellation {
  readonly protocolReason: OperationCancelReason
  readonly blockWait?: BlockWaitTrace
  readonly cause: unknown
  readonly laneId?: number
}

export interface SessionOperation {
  readonly id: bigint
  readonly requestKind: MessageKind
  next(signal?: AbortSignal): Promise<SessionMessage>
  cancel(cause: unknown, protocolReason?: OperationCancelReason): void
}

export type LaneCloseReason = 'retired' | 'replaced' | 'session_closed'

export type LaneTermination =
  | Readonly<{ kind: 'closed'; reason: LaneCloseReason }>
  | Readonly<{ kind: 'physical_failure' | 'authenticated_failure'; failure: unknown }>

export interface SessionLaneIdentity {
  readonly laneId: number
  readonly laneEpoch: number
}

export interface LaneChange extends SessionLaneIdentity {
  readonly type: 'attached' | 'unavailable' | 'detached'
  readonly failure?: unknown
}

export type RootPreloadDecodeResult<T = unknown> =
  | Readonly<{ readonly status: 'admitted'; readonly value: T }>
  | Readonly<{ readonly status: 'invalid'; readonly cause: unknown }>

export interface RequestedReceiverRootPreload<T = unknown> {
  readonly mode: 'request'
  /**
   * Pure protocol/catalog decode-and-validate callback executed during handshake.
   * Returning `{ status: 'admitted', value }` keeps local storage writes after
   * handshake selection while allowing `value` to be `undefined`. Returning
   * `{ status: 'invalid', cause }` emits `catalog_invalid` and fails closed
   * with a `TranscriptError`, while unexpected local exceptions propagate
   * without fabricating a remote protocol violation.
   */
  readonly decode: (
    payload: Uint8Array<ArrayBuffer>,
    signal: AbortSignal,
  ) => Promise<RootPreloadDecodeResult<T>>
}

export type ReceiverRootPreload<T = unknown> =
  | Readonly<{ readonly mode: 'omit' }>
  | RequestedReceiverRootPreload<T>

export interface ReceiverSessionOptions<T = unknown> {
  readonly descriptor: ShareDescriptor
  readonly readSecret: Uint8Array
  readonly initialChannel: FrameChannel
  /** Explicit per-session intent: request + decode for initial joins, omit for reconnect replacements. */
  readonly rootPreload: ReceiverRootPreload<T>
  readonly signal?: AbortSignal
  readonly randomBytes?: (length: number) => Uint8Array
  readonly connectivityCleanup?: () => void | Promise<void>
  readonly protocolTrace?: ProtocolTraceSource
}

/** An absent handshake response is transport uncertainty, before session authority exists. */
export class SessionHandshakeTimeoutError extends Error {
  readonly timeoutMilliseconds: number

  constructor(timeoutMilliseconds: number) {
    super('Protocol session handshake timed out')
    this.name = 'SessionHandshakeTimeoutError'
    this.timeoutMilliseconds = timeoutMilliseconds
  }
}

export class SessionRuntimeError extends Error {
  readonly scope: 'lane' | 'operation' | 'session'

  constructor(
    scope: 'lane' | 'operation' | 'session',
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options)
    this.name = 'SessionRuntimeError'
    this.scope = scope
  }
}

export class SenderStoppedError extends SessionRuntimeError {
  constructor() {
    super('session', 'The sender ended this share')
    this.name = 'SenderStoppedError'
  }
}

/**
 * Raised when the sender declines to admit a delayed request that fell behind
 * its replay window and instructs the receiver to reissue it with a fresh ID.
 * Not a SessionRuntimeError('lane'): the carrier stayed healthy, so generic
 * lane-failure handlers must not automatically demote or retire it.
 */
export class OperationRetryError extends Error {
  readonly reason: number

  constructor(reason = 1, options?: ErrorOptions) {
    super('Operation fell behind the sender replay window and must be retried', options)
    this.name = 'OperationRetryError'
    this.reason = reason
  }
}
