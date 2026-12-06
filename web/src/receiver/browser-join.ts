import { MemoryCatalogPageStore, type CatalogPageStore } from '../catalog/page-store'
import { openShareDescriptor, type ShareDescriptor } from '../catalog/records'
import { admitPreloadedRootPayload, classifyPreloadedRootFailure } from '../catalog/root-preload'
import type { Suite02CapabilityKey } from '../crypto/suite02-link'
import { safeRelayIdentity } from '../network/contracts/relay-endpoint'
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

export interface BrowserRelayJoin extends ProtocolGenerationCore {
  readonly descriptor: ShareDescriptor
  readonly catalogStore: CatalogPageStore
  readonly relayRecovery: RelayRecovery
}

export function joinBrowserRelays(
  relayBases: RelayCandidateSource,
  capability: Suite02CapabilityKey,
  signal: AbortSignal,
  protocolTrace?: ProtocolTraceSource,
  options: InitialJoinOptions = {},
): Promise<BrowserRelayJoin> {
  const relayRecovery = new RelayRecovery(relayBases, options.clock)
  let descriptorAuthenticated = false
  return runInitialJoin({
    ...options, signal, close, relayRecovery,
    observe: observation => {
      observeRecovery(protocolTrace, { correlation: {}, generationId: 0, shareId: capability.shareId }, observation)
      options.observe?.(observation)
    },
    connect: attempt => relayRecovery.race(attempt.signal,
      (relayBase, relaySignal) => connect(relayBase, relaySignal, attempt), close,
      { explicit: attempt.explicitRetry }),
  }).catch((error: unknown) => {
    // Only promote all-relay descriptor AEAD failure while the capability is
    // still unproven; an earlier wave opening a descriptor proves the key.
    if (!descriptorAuthenticated && isDescriptorAuthenticationFailure(error)) {
      throw new InitialDescriptorAuthenticationError(error)
    }
    throw error
  })

  async function connect(relayBase: string, attemptSignal: AbortSignal, attempt: InitialJoinAttempt): Promise<BrowserRelayJoin> {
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
      let catalogStore: CatalogPageStore | undefined
      try {
        const descriptor = await openShareDescriptor(relay.descriptorObject, ownedCapability, {
          observe: event => protocolTrace?.current?.({
            ...event, eventName: 'sender_verification', shareId: capability.shareId,
            correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
          }),
        })
        descriptorAuthenticated = true
        attemptSignal.throwIfAborted()
        // Isolate each racing handshake in its own store so losing relays and
        // retried waves cannot collide or leave stale entries for the winner.
        const attemptStore = new MemoryCatalogPageStore()
        catalogStore = attemptStore
        const untrack = attempt.trackHandshake(relayBase, relay.channel, attemptSignal)
        try {
          session = await ReceiverSessionRuntime.connect({
            descriptor,
            readSecret: ownedCapability.readSecret,
            initialChannel: relay.channel,
            rootPreload: {
              mode: 'request',
              admit: async (payload, signal) => {
                await admitPreloadedRootPayload(attemptStore, descriptor, payload, signal)
              },
              classifyFailure: classifyPreloadedRootFailure,
            },
            signal: attemptSignal,
            ...(protocolTrace === undefined ? {} : { protocolTrace }),
          })
          return Object.freeze({
            relayBase,
            relay,
            descriptor,
            catalogStore: attemptStore,
            session,
            relayLaneId: session.initialLaneId,
            relayRecovery,
          })
        } finally { untrack() }
      } catch (error) {
        catalogStore?.close()
        await relay.close().catch(() => undefined)
        throw error
      }
    } finally {
      ownedCapability.readSecret.fill(0)
    }
  }
}

async function close(core: BrowserRelayJoin): Promise<void> {
  try {
    core.catalogStore.close()
  } catch {
    // Closing a superseded attempt's store cannot interrupt session/relay teardown.
  }
  await Promise.allSettled([core.session.close(), core.relay.close()])
}
