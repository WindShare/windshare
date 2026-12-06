import { openShareDescriptor, type ShareDescriptor } from '../catalog/records'
import type { Suite02CapabilityKey } from '../crypto/suite02-link'
import { safeRelayIdentity } from '../network/contracts/relay-endpoint'
import type { ProtocolTraceSource } from '../session/diagnostics'
import { ReceiverSessionRuntime, type RequestedReceiverRootPreload } from '../session/runtime'
import { dialRelayReceiver } from '../transport/relay/receiver'
import type { ProtocolGenerationCore } from './session-factory'
import { RelayRecovery } from './relay-selection/recovery'
import type { RelayCandidateSource } from './relay-selection/candidates'
import { runInitialJoin, type InitialJoinOptions } from './initial-join'
import type { InitialJoinAttempt } from './connection-attempt/initial'
import { emitRelayDelivery, emitRelayHeartbeat, observeRecovery } from './recovery-observation'
import { InitialDescriptorAuthenticationError, isDescriptorAuthenticationFailure } from './recovery-failure'

export interface RootPreloadAttempt<T> {
  readonly admit: RequestedReceiverRootPreload['admit']
  readonly state: T
  close(): void
}

export interface BrowserRelayJoin<T> extends ProtocolGenerationCore {
  readonly descriptor: ShareDescriptor
  readonly rootPreloadState: T
  readonly relayRecovery: RelayRecovery
}

export interface BrowserRelayJoinOptions<T> extends InitialJoinOptions {
  readonly relayBases: RelayCandidateSource
  readonly capability: Suite02CapabilityKey
  readonly signal: AbortSignal
  readonly prepareRootPreload: (descriptor: ShareDescriptor) => RootPreloadAttempt<T>
  readonly protocolTrace?: ProtocolTraceSource
}

interface CompletedBrowserRelayJoin<T> {
  readonly join: BrowserRelayJoin<T>
  readonly preloadAttempt: Pick<RootPreloadAttempt<T>, 'close'>
}

export function joinBrowserRelays<T>(
  options: BrowserRelayJoinOptions<T>,
): Promise<BrowserRelayJoin<T>> {
  const {
    relayBases,
    capability,
    signal,
    prepareRootPreload,
    protocolTrace,
    ...initialJoinOptions
  } = options
  const relayRecovery = new RelayRecovery(relayBases, initialJoinOptions.clock)
  let descriptorAuthenticated = false
  return runInitialJoin<CompletedBrowserRelayJoin<T>>({
    ...initialJoinOptions, signal, close, relayRecovery,
    observe: observation => {
      observeRecovery(protocolTrace, { correlation: {}, generationId: 0, shareId: capability.shareId }, observation)
      initialJoinOptions.observe?.(observation)
    },
    connect: attempt => relayRecovery.race(attempt.signal,
      (relayBase, relaySignal) => connect(relayBase, relaySignal, attempt), close,
      { explicit: attempt.explicitRetry }),
  }).then(completed => completed.join).catch((error: unknown) => {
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
  ): Promise<CompletedBrowserRelayJoin<T>> {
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
      let preloadAttempt: RootPreloadAttempt<T> | undefined
      try {
        const descriptor = await openShareDescriptor(relay.descriptorObject, ownedCapability, {
          observe: event => protocolTrace?.current?.({
            ...event, eventName: 'sender_verification', shareId: capability.shareId,
            correlation: session === undefined ? {} : { protocolSessionId: session.protocolSessionIdentity },
          }),
        })
        descriptorAuthenticated = true
        attemptSignal.throwIfAborted()
        // Isolate each racing handshake's preload state so losing relays and
        // retried waves cannot collide or leave stale entries for the winner.
        const attemptPreload = prepareRootPreload(descriptor)
        preloadAttempt = attemptPreload
        const untrack = attempt.trackHandshake(relayBase, relay.channel, attemptSignal)
        try {
          session = await ReceiverSessionRuntime.connect({
            descriptor,
            readSecret: ownedCapability.readSecret,
            initialChannel: relay.channel,
            rootPreload: {
              mode: 'request',
              admit: attemptPreload.admit,
            },
            signal: attemptSignal,
            ...(protocolTrace === undefined ? {} : { protocolTrace }),
          })
          return {
            join: Object.freeze({
              relayBase,
              relay,
              descriptor,
              rootPreloadState: attemptPreload.state,
              session,
              relayLaneId: session.initialLaneId,
              relayRecovery,
            }),
            preloadAttempt: attemptPreload,
          }
        } finally { untrack() }
      } catch (error) {
        closeRootPreloadSafely(preloadAttempt)
        await relay.close().catch(() => undefined)
        throw error
      }
    } finally {
      ownedCapability.readSecret.fill(0)
    }
  }
}

async function close<T>(completed: CompletedBrowserRelayJoin<T>): Promise<void> {
  closeRootPreloadSafely(completed.preloadAttempt)
  await Promise.allSettled([completed.join.session.close(), completed.join.relay.close()])
}

function closeRootPreloadSafely(attempt: { close(): void } | undefined): void {
  if (attempt === undefined) return
  try {
    attempt.close()
  } catch {
    // Closing a failed or superseded attempt's preload state cannot interrupt teardown.
  }
}
