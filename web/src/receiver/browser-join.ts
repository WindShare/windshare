import { openShareDescriptor, type ShareDescriptor } from '../catalog/records'
import type { Suite02CapabilityKey } from '../crypto/suite02-link'
import { safeRelayIdentity } from '../network/contracts/relay-endpoint'
import { ProtocolViolationError } from '../protocol/error'
import type { ProtocolTraceSource } from '../session/diagnostics'
import { ReceiverSessionRuntime } from '../session/runtime'
import { dialRelayReceiver } from '../transport/relay/receiver'
import type { ProtocolGenerationCore } from './session-factory'
import { RelayRecovery } from './relay-selection/recovery'
import type { RelayCandidateSource } from './relay-selection/candidates'
import { runInitialJoin, type InitialJoinOptions } from './initial-join'
import type { InitialJoinAttempt } from './connection-attempt/initial'
import { emitRelayDelivery, emitRelayHeartbeat, observeRecovery } from './recovery-observation'
import { InitialDescriptorAuthenticationError, isDescriptorAuthenticationFailure } from './recovery-failure'

/**
 * Pure protocol-level root preload decoder executed inside each racing
 * handshake. Returning an immutable value keeps local storage writes and
 * cache-budget failures out of relay racing and initial-join recovery; remote
 * wire/catalog violations throw `ProtocolViolationError` and are translated
 * into explicit handshake admission rejections.
 */
export type RootPreloadDecoder<T> = (
  descriptor: ShareDescriptor,
  payload: Uint8Array<ArrayBuffer>,
  signal: AbortSignal,
) => Promise<T>

export interface BrowserRelayJoin<T> extends ProtocolGenerationCore {
  readonly descriptor: ShareDescriptor
  readonly preloadedRoot: T | undefined
  readonly relayRecovery: RelayRecovery
}

export interface BrowserRelayJoinOptions<T> extends InitialJoinOptions {
  readonly relayBases: RelayCandidateSource
  readonly capability: Suite02CapabilityKey
  readonly signal: AbortSignal
  readonly decodeRootPreload: RootPreloadDecoder<T>
  readonly protocolTrace?: ProtocolTraceSource
}

export function joinBrowserRelays<T>(
  options: BrowserRelayJoinOptions<T>,
): Promise<BrowserRelayJoin<T>> {
  const {
    relayBases,
    capability,
    signal,
    decodeRootPreload,
    protocolTrace,
    ...initialJoinOptions
  } = options
  const relayRecovery = new RelayRecovery(relayBases, initialJoinOptions.clock, {
    source: protocolTrace, shareId: capability.shareId,
  })
  let descriptorAuthenticated = false
  return runInitialJoin<BrowserRelayJoin<T>>({
    ...initialJoinOptions, signal, close, relayRecovery,
    observe: observation => {
      observeRecovery(protocolTrace, { correlation: {}, generationId: 0, shareId: capability.shareId }, observation, relayRecovery.selection)
      initialJoinOptions.observe?.(observation)
    },
    connect: attempt => relayRecovery.race(attempt.signal,
      (relayBase, relaySignal) => connect(relayBase, relaySignal, attempt), close,
      attempt.intent),
  }).catch((error: unknown) => {
    // Only promote all-relay descriptor AEAD failure while the capability is
    // still unproven; an earlier wave opening a descriptor proves the key.
    if (!descriptorAuthenticated && isDescriptorAuthenticationFailure(error)) {
      throw new InitialDescriptorAuthenticationError(error)
    }
    throw error
  })

  async function connect(
    relayBase: string,
    attemptSignal: AbortSignal,
    attempt: InitialJoinAttempt,
  ): Promise<BrowserRelayJoin<T>> {
    // Losing joins may settle after publication; they never borrow the winner's erased secret.
    const ownedCapability = { ...capability, readSecret: capability.readSecret.slice() }
    try {
      let session: ReceiverSessionRuntime | undefined
      const traceContext = () => ({
        correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
        shareId: capability.shareId,
      })
      const relayIdentity = safeRelayIdentity(relayBase)
      const relay = await dialRelayReceiver(relayBase, ownedCapability, {
        signal: attemptSignal,
        receiveTrace: event => emitRelayDelivery(protocolTrace, event, relayIdentity, traceContext),
        heartbeatTrace: event => emitRelayHeartbeat(protocolTrace, event, relayIdentity, traceContext),
      })
      try {
        const descriptor = await openShareDescriptor(relay.descriptorObject, ownedCapability, {
          observe: event => protocolTrace?.current?.({
            ...event, eventName: 'sender_verification', shareId: capability.shareId,
            correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
          }),
        })
        descriptorAuthenticated = true
        attemptSignal.throwIfAborted()
        const untrack = attempt.trackHandshake(relayBase, relay.channel, attemptSignal)
        try {
          const connected = await ReceiverSessionRuntime.connect({
            descriptor,
            readSecret: ownedCapability.readSecret,
            initialChannel: relay.channel,
            rootPreload: {
              mode: 'request',
              decode: async (payload, decodeSignal) => {
                try {
                  return {
                    status: 'admitted',
                    value: await decodeRootPreload(descriptor, payload, decodeSignal),
                  }
                } catch (error) {
                  if (error instanceof ProtocolViolationError) {
                    return { status: 'invalid', cause: error }
                  }
                  throw error
                }
              },
            },
            signal: attemptSignal,
            ...(protocolTrace === undefined ? {} : { protocolTrace }),
          })
          session = connected.session
          return Object.freeze({
            relayBase,
            relay,
            descriptor,
            preloadedRoot: connected.preloadedRoot,
            session,
            relayLaneId: session.initialLaneId,
            relayRecovery,
          })
        } finally { untrack() }
      } catch (error) {
        await relay.close().catch(() => undefined)
        throw error
      }
    } finally {
      ownedCapability.readSecret.fill(0)
    }
  }
}

async function close<T>(completed: BrowserRelayJoin<T>): Promise<void> {
  await Promise.allSettled([completed.session.close(), completed.relay.close()])
}
