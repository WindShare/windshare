import type {
  HandshakeRootPreloadFailureReason,
  HandshakeRootPreloadTraceEvent,
  ProtocolTraceSource,
} from './diagnostics'
import type { LaneGrant, LaneRejection } from './lane-codec'
import {
  createProtocolOperationIdentity,
  createProtocolSessionIdentity,
  type ProtocolOperationIdentity,
} from './identities'
import {
  SessionRuntimeError,
  SessionHandshakeTimeoutError,
  type HandshakeRootPreloadAdmissionFailureReason,
  type ReceiverSessionOptions,
} from './runtime-types'
import { capacityWaitFailure } from '../contracts/capacity'
import {
  createReceiverHandshake,
  TranscriptError,
  type AcceptedServerHello,
  type AuthenticatedHandshakeIdentity,
  type ReceiverHandshake,
  type ReceiverHandshakeOptions,
  type SessionKeys,
  type TranscriptErrorCode,
} from './transcript'

export const SESSION_HANDSHAKE_TIMEOUT_MILLISECONDS = 30_000

export class LaneAdmissionRejectedError extends SessionRuntimeError {
  readonly rejection: LaneRejection

  constructor(rejection: LaneRejection) {
    super('lane', `Sender rejected lane admission (code ${rejection.code})`)
    this.name = 'LaneAdmissionRejectedError'
    this.rejection = rejection
  }
}

export class LaneAdmissionTransportError extends SessionRuntimeError {
  constructor(message: string, options?: ErrorOptions) {
    super('lane', message, options)
    this.name = 'LaneAdmissionTransportError'
  }
}

export class LaneInstallationError extends SessionRuntimeError {
  constructor(options?: ErrorOptions) {
    super('lane', 'Accepted lane could not be installed', options)
    this.name = 'LaneInstallationError'
  }
}

interface LaneAdmissionIdentity {
  readonly grantOperationId: ProtocolOperationIdentity
  readonly laneId: number
  readonly laneEpoch: number
}

/**
 * Authentication and local installation are separate settlement facts. Keeping
 * them in one closed result prevents a later lifecycle signal from erasing a
 * sender-authenticated disposition when publication fails locally.
 */
export type LaneAdmissionResult =
  | {
      readonly disposition: 'unverified'
      readonly installation: 'not-attempted'
      readonly error: unknown
    }
  | (LaneAdmissionIdentity & {
      readonly disposition: 'rejected'
      readonly installation: 'not-attempted'
      readonly rejection: LaneRejection
      readonly error: LaneAdmissionRejectedError
    })
  | (LaneAdmissionIdentity & {
      readonly disposition: 'accepted'
      readonly installation: 'failed'
      readonly error: LaneInstallationError
    })
  | (LaneAdmissionIdentity & {
      readonly disposition: 'accepted'
      readonly installation: 'installed'
    })

export interface LaneGrantRequestOptions {
  readonly laneId?: number
  readonly signal?: AbortSignal
}

export interface LaneAdoptionOptions {
  readonly signal?: AbortSignal
}

export async function readLaneAdmission(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  signal?: AbortSignal,
): Promise<Uint8Array<ArrayBuffer>> {
  signal?.throwIfAborted()
  if (signal === undefined) {
    const result = await reader.read()
    if (result.done) {
      throw new LaneAdmissionTransportError('Candidate lane closed before admission')
    }
    return result.value.slice()
  }
  return new Promise<Uint8Array<ArrayBuffer>>((resolve, reject) => {
    let settled = false
    const finish = (operation: () => void) => {
      if (settled) return
      settled = true
      signal.removeEventListener('abort', aborted)
      operation()
    }
    const aborted = () => {
      const reason = signal.reason ?? new DOMException('Lane admission aborted', 'AbortError')
      reader.cancel(reason).catch(() => undefined)
      finish(() => reject(reason))
    }
    signal.addEventListener('abort', aborted, { once: true })
    reader.read().then(
      (result) => finish(() => {
        if (result.done) {
          reject(new LaneAdmissionTransportError('Candidate lane closed before admission'))
        } else {
          resolve(result.value.slice())
        }
      }),
      (error: unknown) => finish(() => reject(error)),
    )
  })
}

export function laneAdmissionIdentity(grant: LaneGrant): LaneAdmissionIdentity {
  return Object.freeze({
    grantOperationId: createProtocolOperationIdentity(grant.grantOperationId),
    laneId: grant.laneId,
    laneEpoch: grant.laneEpoch,
  })
}

export interface EstablishedReceiver {
  readonly keys: SessionKeys
  readonly receiverInstanceId: Uint8Array<ArrayBuffer>
  readonly reader: ReadableStreamDefaultReader<Uint8Array>
}

// Installation transfers reader ownership only after authentication. Every failure,
// including installation, retires the same channel and handshake secret.
export async function establishReceiver<T>(
  options: ReceiverSessionOptions,
  install: (established: EstablishedReceiver) => T,
): Promise<T> {
  const deadline = deadlineSignal(options.signal, SESSION_HANDSHAKE_TIMEOUT_MILLISECONDS,
    new SessionHandshakeTimeoutError(SESSION_HANDSHAKE_TIMEOUT_MILLISECONDS))
  const requested = options.rootPreload.mode === 'request'
  const handshakeOptions: ReceiverHandshakeOptions = {
    descriptor: options.descriptor,
    readSecret: options.readSecret,
    requestRootPreload: requested,
    ...(options.randomBytes === undefined ? {} : { randomBytes: options.randomBytes }),
  }
  let handshake: ReceiverHandshake | undefined
  let reader: ReadableStreamDefaultReader<Uint8Array> | undefined
  let keys: SessionKeys | undefined
  try {
    deadline.signal.throwIfAborted()
    handshake = await createReceiverHandshake(handshakeOptions)
    reader = options.initialChannel.frames.getReader()
    const handshakeStartedAt = performance.now()
    await options.initialChannel.send(handshake.clientHello, deadline.signal)
    const response = await readLaneAdmission(reader, deadline.signal)
    const handshakeRttMilliseconds = Math.max(0, performance.now() - handshakeStartedAt)
    const accepted = await acceptServerHelloWithTrace(
      handshake, response, requested, handshakeRttMilliseconds, options.protocolTrace,
    )
    keys = accepted.keys
    const admitted = await admitPreloadedRootWithTrace(
      accepted, options.rootPreload, deadline.signal, handshakeRttMilliseconds, options.protocolTrace,
    )
    emitHandshakeRootPreload(options.protocolTrace, () => buildPreloadSettledEvent(
      accepted, admitted, requested, handshakeRttMilliseconds,
    ))
    return install({
      keys,
      receiverInstanceId: handshake.receiverInstanceId,
      reader,
    })
  } catch (error) {
    const failure = error instanceof SessionHandshakeTimeoutError
      ? capacityWaitFailure(options.initialChannel, error) : error
    keys?.receiverToSenderKey.fill(0)
    keys?.senderToReceiverKey.fill(0)
    handshake?.discard()
    await reader?.cancel(error).catch(() => undefined)
    reader?.releaseLock()
    await options.initialChannel.close().catch(() => undefined)
    throw failure
  } finally { deadline.close() }
}

export function deadlineSignal(
  parent: AbortSignal | undefined,
  milliseconds: number,
  timeout: Error,
): { readonly signal: AbortSignal; readonly close: () => void } {
  const controller = new AbortController()
  const abort = () => controller.abort(
    parent?.reason ?? new DOMException('Operation aborted', 'AbortError'),
  )
  parent?.addEventListener('abort', abort, { once: true })
  if (parent?.aborted) abort()
  const timer = globalThis.setTimeout(() => {
    controller.abort(timeout)
  }, milliseconds)
  return {
    signal: controller.signal,
    close: () => {
      globalThis.clearTimeout(timer)
      parent?.removeEventListener('abort', abort)
    },
  }
}

function transcriptPreloadFailureReason(code: TranscriptErrorCode): HandshakeRootPreloadFailureReason {
  switch (code) {
    case 'unsolicited_root_preload': return 'unsolicited'
    case 'invalid_root_preload_length': return 'invalid_length'
    case 'root_preload_auth_failed': return 'auth_failed'
  }
}

function sessionCorrelation(identity: AuthenticatedHandshakeIdentity) {
  return Object.freeze({
    protocolSessionId: createProtocolSessionIdentity(identity.protocolSessionId),
    lane: Object.freeze({ id: identity.initialLaneId, epoch: identity.initialLaneEpoch }),
  })
}

async function acceptServerHelloWithTrace(
  handshake: ReceiverHandshake,
  response: Uint8Array,
  requested: boolean,
  handshakeRttMilliseconds: number,
  protocolTrace: ProtocolTraceSource | undefined,
): Promise<AcceptedServerHello> {
  try {
    return await handshake.acceptServerHello(response)
  } catch (error) {
    if (error instanceof TranscriptError && error.code !== undefined) {
      const failureReason = transcriptPreloadFailureReason(error.code)
      const ciphertextBytes = error.ciphertextBytes
      const sessionIdentity = error.sessionIdentity
      emitHandshakeRootPreload(protocolTrace, () => ({
        eventName: 'handshake_root_preload',
        requested,
        outcome: 'rejected',
        failureReason,
        ...(ciphertextBytes === undefined ? {} : { ciphertextBytes }),
        handshakeRttMilliseconds,
        correlation: sessionIdentity === undefined ? Object.freeze({}) : sessionCorrelation(sessionIdentity),
      }))
    }
    throw error
  }
}

async function admitPreloadedRootWithTrace(
  accepted: AcceptedServerHello,
  rootPreload: ReceiverSessionOptions['rootPreload'],
  signal: AbortSignal,
  handshakeRttMilliseconds: number,
  protocolTrace: ProtocolTraceSource | undefined,
): Promise<boolean> {
  const requested = rootPreload.mode === 'request'
  try {
    signal.throwIfAborted()
    if (accepted.preloadedRootCatalog === undefined) return false
    if (rootPreload.mode !== 'request') {
      throw new SessionRuntimeError('session', 'Received root preload without an admission handler')
    }
    await rootPreload.admit(accepted.preloadedRootCatalog, signal)
    signal.throwIfAborted()
    return true
  } catch (error) {
    if (accepted.preloadedRootCatalog !== undefined) {
      const failureReason = classifyPreloadFailure(
        error,
        signal,
        rootPreload.mode === 'request' ? rootPreload.classifyFailure : undefined,
      )
      emitHandshakeRootPreload(protocolTrace, () => ({
        eventName: 'handshake_root_preload',
        requested,
        outcome: 'rejected',
        failureReason,
        ciphertextBytes: accepted.rootPreloadCiphertextBytes,
        handshakeRttMilliseconds,
        correlation: sessionCorrelation(accepted.keys),
      }))
    }
    throw error
  } finally {
    // Wipe raw decrypted catalog bytes immediately after admission so neither
    // SessionKeys nor the long-lived runtime retains a second copy.
    accepted.preloadedRootCatalog?.fill(0)
  }
}

function classifyPreloadFailure(
  error: unknown,
  signal: AbortSignal,
  classifyFailure: ((error: unknown) => HandshakeRootPreloadAdmissionFailureReason) | undefined,
): HandshakeRootPreloadFailureReason {
  if (signal.aborted) return 'canceled'
  if (classifyFailure === undefined) return 'catalog_invalid'
  try {
    return classifyFailure(error)
  } catch {
    return 'catalog_invalid'
  }
}

function buildPreloadSettledEvent(
  accepted: AcceptedServerHello,
  admitted: boolean,
  requested: boolean,
  handshakeRttMilliseconds: number,
): HandshakeRootPreloadTraceEvent {
  const correlation = sessionCorrelation(accepted.keys)
  if (admitted) {
    return {
      eventName: 'handshake_root_preload',
      requested: true,
      outcome: 'admitted',
      ciphertextBytes: accepted.rootPreloadCiphertextBytes,
      handshakeRttMilliseconds,
      correlation,
    }
  }
  if (requested) {
    return {
      eventName: 'handshake_root_preload',
      requested: true,
      outcome: 'omitted',
      omissionReason: 'sender_omitted',
      handshakeRttMilliseconds,
      correlation,
    }
  }
  return {
    eventName: 'handshake_root_preload',
    requested: false,
    outcome: 'omitted',
    omissionReason: 'not_requested',
    handshakeRttMilliseconds,
    correlation,
  }
}

function emitHandshakeRootPreload(
  source: ProtocolTraceSource | undefined,
  createEvent: () => HandshakeRootPreloadTraceEvent,
): void {
  try {
    const observer = source?.current
    if (observer === undefined) return
    observer(Object.freeze(createEvent()))
  } catch {
    // Diagnostic observation cannot acquire handshake or session authority.
  }
}
