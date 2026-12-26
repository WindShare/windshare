import type { ShareDescriptor } from '../catalog/records'
import {
  ReceiverConnectivity,
  type ConnectivityPolicy,
  type ContentLaneAdmissionObservation,
  type ContentLaneDetachmentObservation,
} from '../connectivity/receiver-policy'
import type { OfferChannelFactory } from '../connectivity/peer-offer'
import type { ConnectivityTraceSource } from '../connectivity/diagnostics'
import type { PeerRecoveryDependencies } from '../connectivity/peer-set/path'
import {
  BlockBroker,
  BlockDispatchSequenceAuthority,
  LaneSet,
  type BlockDispatchObservation,
  type BlockRouteObservation,
} from '../content/broker'
import { RevisionService, SessionBlockLane } from '../content/session-services'
import { safeRelayIdentity } from '../network/contracts/relay-endpoint'
import type { ProtocolTraceSource } from '../session/diagnostics'
import type { ReceiverSessionRuntime } from '../session/runtime'
import type { LaneChange } from '../session/runtime-types'
import type { OperationAvailability } from './operation-recovery'
import type { ReceiverPathActivity } from './path-activity'
import { reconnectPhase, requireBackoff, waitingReconnectBackoff, type ReconnectClock } from './recovery-clock'
import { recoveryRetry } from './recovery-failure'
import { observeRecovery, traceContentRetry, traceContentScheduling } from './recovery-observation'
import type { RecoveryWake } from './recovery-wake'
import { ReceiverRelaySet } from './relay-set'
import type { ProtocolGenerationCore, ReceiverSessionFactory } from './session-factory'
import type { ContentGeneration } from './supervised-content'

export interface ReceiverGeneration extends ContentGeneration {
  readonly broker: BlockBroker
  readonly relays: ReceiverRelaySet
  readonly session: ReceiverSessionRuntime
  readonly connectivity: ReceiverConnectivity
  availability: OperationAvailability
  retired: boolean
  close(): Promise<void>
}

interface ReceiverGenerationDependencies {
  readonly descriptor: ShareDescriptor
  readonly factory: ReceiverSessionFactory
  readonly policy: ConnectivityPolicy
  readonly clock: ReconnectClock
  readonly recoveryWake: RecoveryWake
  readonly backoffMilliseconds: (attempt: number) => number
  readonly pathActivity: ReceiverPathActivity
  readonly offersFactory: (() => OfferChannelFactory) | undefined
  readonly randomBytes: ((length: number) => Uint8Array) | undefined
  readonly nativePeerUsable: (() => boolean) | undefined
  readonly protocolTrace: ProtocolTraceSource | undefined
  readonly connectivityTrace: ConnectivityTraceSource | undefined
  readonly peerRecovery: PeerRecoveryDependencies
  readonly onBlockDispatched: ((observation: BlockDispatchObservation) => void) | undefined
  readonly onBlockFetched: ((observation: BlockRouteObservation) => void) | undefined
  readonly onContentLaneAdmitted: ((observation: ContentLaneAdmissionObservation) => void) | undefined
  readonly onContentLaneDetached: ((observation: ContentLaneDetachmentObservation) => void) | undefined
  readonly onLaneChanged: (generation: ReceiverGeneration, change: LaneChange) => void
  readonly onRelayFailure: (error: unknown) => 'retry' | 'stop'
}

/**
 * Assembles one session's content and transport resources with matching teardown.
 * Publication and failure authority stay with the supervisor that owns the share.
 */
export class ReceiverGenerationFactory {
  readonly #options: ReceiverGenerationDependencies
  // Replacement sessions continue the joined share's single route-evidence stream.
  readonly #dispatchSequence = new BlockDispatchSequenceAuthority()

  constructor(options: ReceiverGenerationDependencies) {
    this.#options = options
  }

  create(generationId: number, core: ProtocolGenerationCore): ReceiverGeneration {
    const options = this.#options
    const lanes = new LaneSet(
      {
        dispatchSequence: this.#dispatchSequence,
        ...(options.onBlockDispatched === undefined
          ? {}
          : { onBlockDispatched: options.onBlockDispatched }),
        onRequestScheduled: fact => options.protocolTrace?.current?.({
          ...fact, eventName: 'request_scheduling',
          correlation: { protocolSessionId: core.session.protocolSessionIdentity,
            lane: { id: fact.laneId, epoch: fact.laneEpoch } },
        }),
        schedulingTraceEnabled: () => options.protocolTrace?.current !== undefined,
        onBlockScheduled: (fact) =>
          traceContentScheduling(fact, core.session.protocolSessionIdentity, options.protocolTrace),
        onRescueWithdrawn: ({ laneId, laneEpoch, ...fact }) => options.protocolTrace?.current?.({
          ...fact, eventName: 'content_rescue_withdrawn',
          correlation: { protocolSessionId: core.session.protocolSessionIdentity, lane: { id: laneId, epoch: laneEpoch } },
        }),
        onBlockRetry: fact => traceContentRetry(fact, core.session.protocolSessionIdentity, options.protocolTrace),
        onBlockFetched: fact => {
          options.pathActivity.fetched(generationId, fact)
          options.onBlockFetched?.(fact)
        },
        onBlockDelivered: (fact, timing) => options.protocolTrace?.current?.({
          eventName: 'content_delivery', dispatchSequence: fact.dispatchSequence, usefulBytes: fact.usefulBytes, ...timing,
          correlation: { protocolSessionId: core.session.protocolSessionIdentity, lane: { id: fact.laneId, epoch: fact.laneEpoch } },
        }),
      },
    )
    lanes.requests.add({ id: core.session.initialLaneId, epoch: core.session.keys.initialLaneEpoch, route: 'application-relay' })
    const brokerOwner: { current?: BlockBroker } = {}
    let revisions: RevisionService | undefined
    let broker: BlockBroker | undefined
    let connectivity: ReceiverConnectivity | undefined
    let unsubscribe: (() => void) | undefined
    let closeTask: Promise<void> | undefined
    try {
      revisions = new RevisionService(
        core.session,
        options.descriptor,
        lanes,
        {
          onLeaseRetirement: fact => options.protocolTrace?.current?.({
            ...fact, eventName: 'lease_retirement',
            correlation: { protocolSessionId: core.session.protocolSessionIdentity },
          }),
          beforeLeaseRelease: (leaseId) => brokerOwner.current?.waitForLeaseIdle(leaseId) ??
            Promise.reject(new Error('Generation block broker is unavailable during lease release')),
        },
      )
      const revisionService = revisions
      broker = new BlockBroker(lanes, {
        validateDemand: (demand) => revisionService.leaseError(demand.leaseId),
      })
      brokerOwner.current = broker
      connectivity = new ReceiverConnectivity({
        policy: options.policy,
        session: core.session,
        lanes,
        relayLaneId: core.relayLaneId,
        createBlockLane: (lane) => new SessionBlockLane(
          lane,
          core.session,
          revisionService,
        ),
        ...(options.offersFactory === undefined ? {} : { offers: options.offersFactory() }),
        ...(options.randomBytes === undefined ? {} : { randomBytes: options.randomBytes }),
        ...(options.nativePeerUsable === undefined
          ? {}
          : { nativePeerUsable: options.nativePeerUsable }),
        ...(options.connectivityTrace === undefined
          ? {}
          : { connectivityTrace: options.connectivityTrace }),
        peerRecovery: options.peerRecovery,
        onContentLaneAdmitted: (lane) => {
          options.pathActivity.admitted(generationId, lane)
          options.onContentLaneAdmitted?.(lane)
        },
        onContentLaneDetached: (lane) => {
          options.pathActivity.detached(generationId, lane)
          options.onContentLaneDetached?.(lane)
        },
      })
      const generation: ReceiverGeneration = {
        id: generationId,
        relays: new ReceiverRelaySet({
          initial: core,
          factory: options.factory,
          waitForDemand: async (signal) => {
            // A frozen link includes dormant sender fallbacks. Retrying them while
            // current lanes meet demand only creates registration pressure.
            const demandRecheckMilliseconds = 1_000
            while (!signal.aborted && core.session.availableLaneIds().length > 0 &&
              lanes.schedulingDemand().networkWaitingBytes === 0) {
              await options.recoveryWake.sleep(options.clock, demandRecheckMilliseconds, signal)
            }
          },
          admit: (laneId) => connectivity!.addRelayLane(laneId),
          sleep: async (attempt, signal, elapsed, error, relayBase) => {
            const now = options.clock.now()
            const retry = recoveryRetry(error, now)
            const required = Math.max(0, (retry?.retryAt ?? now) - now)
            const phase = retry?.reason === 'bandwidth' ? 'waiting' : reconnectPhase(attempt, elapsed)
            const delay = Math.max(required, phase === 'waiting'
              ? waitingReconnectBackoff() : requireBackoff(options.backoffMilliseconds(attempt)))
            observeRecovery(options.protocolTrace, { generationId, relayIdentity: safeRelayIdentity(relayBase), shareInstanceId: options.descriptor.shareInstanceId,
              correlation: { protocolSessionId: core.session.protocolSessionIdentity } },
            { attempt, phase, transition: 'waiting', delayMilliseconds: delay, failure: error,
               waitReason: retry?.reason ?? 'backoff' })
            if (required > 0) await options.clock.sleep(delay, signal)
            else await options.recoveryWake.sleep(options.clock, delay, signal)
          },
          now: () => options.clock.now(),
          observe: (relayBase, observation) => observeRecovery(options.protocolTrace,
            { generationId, relayIdentity: safeRelayIdentity(relayBase), shareInstanceId: options.descriptor.shareInstanceId,
              correlation: { protocolSessionId: core.session.protocolSessionIdentity } }, observation),
          failure: options.onRelayFailure,
        }),
        session: core.session,
        lanes,
        revisions,
        broker,
        connectivity,
        availability: Object.freeze({ generationId, revision: 0 }),
        retired: false,
        close: () => {
          closeTask ??= closeGeneration(generation, unsubscribe)
          return closeTask
        },
      }
      unsubscribe = core.session.subscribeLaneChanges((change) =>
        options.onLaneChanged(generation, change))
      connectivity.beginBrowse()
      return generation
    } catch (error) {
      connectivity?.close().catch(() => undefined)
      broker?.close()
      revisions?.close()
      lanes.close()
      throw error
    }
  }
}

async function closeGeneration(
  generation: ReceiverGeneration,
  unsubscribe: (() => void) | undefined,
): Promise<void> {
  generation.retired = true
  unsubscribe?.()
  generation.broker.close()
  generation.revisions.close()
  generation.lanes.close()
  await Promise.allSettled([
    generation.connectivity.close(),
    generation.session.close(),
    generation.relays.close(),
  ])
}
