import { openShareDescriptor, type ShareDescriptor } from '../catalog/records'
import { equalBytes } from '../crypto/bytes'
import type { Suite02CapabilityKey } from '../crypto/suite02-link'
import { safeRelayIdentity } from '../network/contracts/relay-endpoint'
import type { ProtocolTraceSource } from '../session/diagnostics'
import { ReceiverSessionRuntime, type ReceiverSessionOptions } from '../session/runtime'
import {
  dialRelayReceiver,
  type RelayReceiverConnection,
} from '../transport/relay/receiver'

import type { RelayCandidateSource } from './relay-selection/candidates'
import { RelayRecovery, type ReconnectIntent } from './relay-selection/recovery'
import { AllRelaysStoppedError, StaleShareInstanceError } from './recovery-failure'
import { emitRelayDelivery, emitRelayHeartbeat } from './recovery-observation'

export const RELAY_LANE_ADMISSION_TIMEOUT_MILLISECONDS = 30_000

export interface ProtocolGenerationCore {
  readonly relayBase: string
  readonly relay: RelayReceiverConnection
  readonly session: ReceiverSessionRuntime
  readonly relayLaneId: number
}

export interface AttachedRelay {
  readonly relay: RelayReceiverConnection
  readonly laneId: number
  readonly laneEpoch: number
}

export interface ReceiverSessionFactory {
  readonly relayBases: readonly string[]
  observeRelayBases?(observer: (bases: readonly string[]) => void): () => void
  readonly relayRecovery?: Pick<RelayRecovery, 'nextRetry' | 'waitContext' | 'selection'>
  connectFresh(signal: AbortSignal, intent: ReconnectIntent): Promise<ProtocolGenerationCore>
  attachRelay(
    session: ReceiverSessionRuntime,
    signal: AbortSignal,
    relayBase: string,
  ): Promise<AttachedRelay>
  close(): void
}

export type BrowserSessionFactoryOptions = {
  readonly capability: Suite02CapabilityKey
  readonly onRelaysStopped?: (capability: Suite02CapabilityKey) => Promise<void>
  readonly descriptor: ShareDescriptor
  readonly descriptorObject: Uint8Array
  readonly dialRelay?: typeof dialRelayReceiver
  readonly openDescriptor?: typeof openShareDescriptor
  readonly protocolTrace?: ProtocolTraceSource
  readonly connectSession?: (
    options: ReceiverSessionOptions,
  ) => Promise<ReceiverSessionRuntime>
} & ({ readonly relayBases: RelayCandidateSource } | { readonly relayRecovery: RelayRecovery })

/**
 * Owns the capability copy needed to authenticate every relay redial. Relay IDs
 * remain delivery-only; only an authenticated descriptor can enter a generation.
 */
export class BrowserSessionFactory implements ReceiverSessionFactory {
  readonly #relayRecovery: RelayRecovery
  readonly #capability: Suite02CapabilityKey
  readonly #onRelaysStopped: BrowserSessionFactoryOptions['onRelaysStopped']
  readonly #descriptor: ShareDescriptor
  readonly #descriptorObject: Uint8Array<ArrayBuffer>
  readonly #dialRelay: typeof dialRelayReceiver
  readonly #openDescriptor: typeof openShareDescriptor
  readonly #protocolTrace: ProtocolTraceSource | undefined
  readonly #connectSession: (
    options: ReceiverSessionOptions,
  ) => Promise<ReceiverSessionRuntime>
  #closed = false

  constructor(options: BrowserSessionFactoryOptions) {
    this.#relayRecovery = 'relayRecovery' in options ? options.relayRecovery : new RelayRecovery(options.relayBases, undefined, {
      source: options.protocolTrace, shareId: options.capability.shareId,
    })
    this.#onRelaysStopped = options.onRelaysStopped
    this.#capability = Object.freeze({
      suite: options.capability.suite,
      readSecret: options.capability.readSecret.slice(),
      pkHash: options.capability.pkHash.slice(),
      shareIdRaw: options.capability.shareIdRaw.slice(),
      shareId: options.capability.shareId,
    })
    this.#descriptor = options.descriptor
    this.#descriptorObject = options.descriptorObject.slice()
    this.#dialRelay = options.dialRelay ?? dialRelayReceiver
    this.#openDescriptor = options.openDescriptor ?? openShareDescriptor
    this.#protocolTrace = options.protocolTrace
    this.#connectSession = options.connectSession ?? (async (sessionOptions) =>
      (await ReceiverSessionRuntime.connect(sessionOptions)).session)
  }

  async connectFresh(signal: AbortSignal, intent: ReconnectIntent = 'automatic'): Promise<ProtocolGenerationCore> {
    this.#requireOpen()
    try {
      return await this.#relayRecovery.race(signal,
        (relayBase, attemptSignal) => this.#connectFreshRelay(relayBase, attemptSignal),
        async (core) => { await Promise.allSettled([core.session.close(), core.relay.close()]) }, intent)
    } catch (error) {
      // Freeze evidence before writers see the terminal error and the session erases its key.
      if (error instanceof AllRelaysStoppedError && !this.#closed && this.#onRelaysStopped) {
        try { await this.#onRelaysStopped(this.#capability) } catch { /* Cleanup cannot replace the stop. */ }
      }
      throw error
    }
  }

  get relayBases(): readonly string[] { return this.#relayRecovery.candidates.bases }
  observeRelayBases(observer: (bases: readonly string[]) => void): () => void { return this.#relayRecovery.candidates.observe(observer) }
  get relayRecovery(): Pick<RelayRecovery, 'nextRetry' | 'waitContext' | 'selection'> { return this.#relayRecovery }

  async #connectFreshRelay(relayBase: string, signal: AbortSignal): Promise<ProtocolGenerationCore> {
    let session: ReceiverSessionRuntime | undefined
    const relay = await this.#dialValidatedRelay(relayBase, signal, () => session)
    try {
      // Replacement sessions reuse the already-populated catalog store, so
      // omitting root preload keeps reconnect handshakes minimal.
      session = await this.#connectSession({
        descriptor: this.#descriptor,
        readSecret: this.#capability.readSecret,
        initialChannel: relay.channel,
        rootPreload: { mode: 'omit' },
        signal,
        ...(this.#protocolTrace === undefined ? {} : { protocolTrace: this.#protocolTrace }),
      })
      return Object.freeze({
        relayBase,
        relay,
        session,
        relayLaneId: session.initialLaneId,
      })
    } catch (error) {
      await relay.close().catch(() => undefined)
      throw error
    }
  }

  async attachRelay(
    session: ReceiverSessionRuntime,
    signal: AbortSignal,
    relayBase: string,
  ): Promise<AttachedRelay> {
    this.#requireOpen()
    if (!this.relayBases.includes(relayBase)) throw new TypeError('Relay endpoint is not configured')
    return this.#relayRecovery.attach(relayBase, signal, () => this.#attachRelay(session, signal, relayBase))
  }

  async #attachRelay(
    session: ReceiverSessionRuntime,
    signal: AbortSignal,
    relayBase: string,
  ): Promise<AttachedRelay> {
    const relay = await this.#dialValidatedRelay(relayBase, signal, () => session)
    const admission = relayAdmissionDeadline(signal)
    try {
      // A redial gets a new delivery route and a new logical lane grant. It
      // never treats RelaySessionID as ProtocolSession resumption authority.
      const grant = await session.requestLaneGrant(0, { signal: admission.signal })
      const result = await session.adoptGrantedLane(
        relay.channel,
        grant,
        { signal: admission.signal },
      )
      if (result.installation !== 'installed') throw result.error
      return Object.freeze({ relay, laneId: grant.laneId, laneEpoch: grant.laneEpoch })
    } catch (error) {
      await relay.close().catch(() => undefined)
      throw error
    } finally {
      admission.close()
    }
  }

  close(): void {
    if (this.#closed) return
    this.#closed = true
    this.#capability.readSecret.fill(0)
    this.#capability.pkHash.fill(0)
    this.#capability.shareIdRaw.fill(0)
  }

  async #dialValidatedRelay(relayBase: string, signal: AbortSignal,
    currentSession: () => ReceiverSessionRuntime | undefined,
  ): Promise<RelayReceiverConnection> {
    const relayIdentity = safeRelayIdentity(relayBase)
    const relay = await this.#dialRelay(relayBase, this.#capability, {
      signal,
      receiveTrace: event => emitRelayDelivery(this.#protocolTrace, event, relayIdentity, () => {
        const session = currentSession()
        return { correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
          shareId: this.#capability.shareId, shareInstanceId: this.#descriptor.shareInstanceId }
      }),
      heartbeatTrace: event => emitRelayHeartbeat(this.#protocolTrace, event, relayIdentity, () => {
        const session = currentSession()
        return { correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
          shareId: this.#capability.shareId, shareInstanceId: this.#descriptor.shareInstanceId }
      }),
    })
    try {
      const candidate = await this.#openDescriptor(relay.descriptorObject, this.#capability)
      requireSameDescriptor(this.#descriptor, candidate)
      if (!equalBytes(this.#descriptorObject, relay.descriptorObject)) {
        throw new StaleShareInstanceError(
          'Relay redial equivocated on the authenticated descriptor object',
        )
      }
      return relay
    } catch (error) {
      await relay.close().catch(() => undefined)
      throw error
    }
  }

  #requireOpen(): void {
    if (this.#closed) throw new Error('Receiver session factory is closed')
  }
}

function relayAdmissionDeadline(parent: AbortSignal): {
  readonly signal: AbortSignal
  readonly close: () => void
} {
  const controller = new AbortController()
  const abort = () => controller.abort(
    parent.reason ?? new DOMException('Relay lane admission aborted', 'AbortError'),
  )
  parent.addEventListener('abort', abort, { once: true })
  if (parent.aborted) abort()
  const timer = globalThis.setTimeout(() => {
    controller.abort(new DOMException('Relay lane admission timed out', 'TimeoutError'))
  }, RELAY_LANE_ADMISSION_TIMEOUT_MILLISECONDS)
  return Object.freeze({
    signal: controller.signal,
    close: () => {
      globalThis.clearTimeout(timer)
      parent.removeEventListener('abort', abort)
    },
  })
}

function requireSameDescriptor(expected: ShareDescriptor, candidate: ShareDescriptor): void {
  if (!equalBytes(expected.shareInstance, candidate.shareInstance)) {
    throw new StaleShareInstanceError('Relay redial returned another ShareInstance')
  }
  if (
    !equalBytes(expected.sender.publicKey, candidate.sender.publicKey) ||
    !equalBytes(expected.syntheticRoot, candidate.syntheticRoot) ||
    expected.chunkSize !== candidate.chunkSize ||
    expected.capabilities !== candidate.capabilities ||
    expected.createdAtSeconds !== candidate.createdAtSeconds ||
    expected.pathPolicy !== candidate.pathPolicy
  ) {
    throw new StaleShareInstanceError(
      'Relay redial equivocated on an authenticated descriptor identity',
    )
  }
}
