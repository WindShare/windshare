import { BuiltinNetwork } from '../network/builtin'
import type { ShareReport } from '../network/report'
import {
  CatalogClient,
  type CatalogScanProgressListener,
} from '../../catalog/client'
import { type CatalogEntry, type CatalogPage, type ShareDescriptor } from '../../catalog/records'
import {
  SelectionPolicy,
  type FrozenSelectionPolicy,
} from '../../catalog/selection'
import { snapshotCatalogPath } from '../../catalog/path-policy'
import type { OfferChannelFactory } from '../../connectivity/peer-offer'
import type { ConnectivityTraceSource } from '../../connectivity/diagnostics'
import type { PeerRecoveryDependencies } from '../../connectivity/peer-set/path'
import type {
  ConnectivityActivation,
  ContentLaneAdmissionObservation,
  ContentLaneDetachmentObservation,
} from '../../connectivity/receiver-policy'
import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import { capabilityFromInput } from './capability-input'
import { encodeBase64Url } from '../../crypto/bytes'
import { BrowserSessionFactory } from '../../receiver/session-factory'
import { joinBrowserRelays } from '../../receiver/browser-join'
import type { InitialJoinOptions } from '../../receiver/initial-join'
import { receiverRelayBases, type RelayCandidateSource } from '../../receiver/relay-selection/candidates'
import type { ReceiverPathActivitySnapshot } from '../../receiver/path-activity'
import type { ConnectivityPolicy } from '../../connectivity/receiver-policy'
import { ReceiverReconnectSupervisor } from '../../receiver/supervisor'
import type { ProtocolGenerationListener } from '../../receiver/supervisor'
import type { ProtocolTraceSource } from '../../session/diagnostics'
import type { ProtocolSessionIdentity } from '../../session/identities'
import type { ReceiverSessionRuntime } from '../../session/runtime'
import type {
  BlockDispatchObservation,
  BlockRouteObservation,
} from '../../content/broker'
import { FilePreview } from '../../preview/preview'
import { inspectSelectionShape, type SelectionShape } from '../../transfer/discovery'
import { TransferJob, type TransferJobOptions } from '../../transfer/job'
import type { TransferOutputSession } from '../../transfer/output-port'
import { type RelayReceiverConnection } from '../../transport/relay/receiver'

export interface BrowseDirectory {
  readonly id: Uint8Array<ArrayBuffer>
  readonly idText: string
  readonly path: readonly string[]
  readonly ancestry: readonly string[]
}

export interface BrowsePage {
  readonly directory: BrowseDirectory
  readonly pageIndex: number
  readonly pageCount: number
  readonly omittedCount: bigint
  readonly entries: readonly CatalogEntry[]
}

export class BrowseNavigationError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'BrowseNavigationError'
  }
}

export class JoinedBrowserShare {
  readonly descriptor: ShareDescriptor
  readonly recoveryIdentity: string
  readonly report: ShareReport | undefined
  #selection = new SelectionPolicy(true)

  get selection(): SelectionPolicy { return this.#selection }

  replaceSelection(selection: SelectionPolicy): void {
    this.#selection = selection
  }

  selectOnlyFile(entry: CatalogEntry, ancestry: readonly string[]): void {
    if (entry.kind !== 'file') throw new TypeError('Single-file selection requires a file')
    const selection = new SelectionPolicy(false)
    selection.toggle(entry, ancestry)
    this.#selection = selection
  }
  readonly #supervisor: ReceiverReconnectSupervisor
  readonly #catalog: CatalogClient
  #prefetchController: AbortController | undefined
  #prefetchGeneration = 0
  #closeTask: Promise<void> | undefined

  constructor(options: {
    readonly descriptor: ShareDescriptor
    readonly supervisor: ReceiverReconnectSupervisor
    readonly catalog: CatalogClient
    readonly recoveryIdentity: string
    readonly report?: ShareReport
  }) {
    this.descriptor = options.descriptor
    this.recoveryIdentity = options.recoveryIdentity
    this.report = options.report
    this.#supervisor = options.supervisor
    this.#catalog = options.catalog
  }

  subscribeConnection(listener: (snapshot: import('../../receiver/connection-state').ReceiverConnectionSnapshot) => void): () => void {
    return this.#supervisor.connection.subscribe(listener)
  }

  requestReconnect(): void { this.#supervisor.requestReconnect() }

  subscribePathActivity(listener: (snapshot: ReceiverPathActivitySnapshot) => void): () => void {
    return this.#supervisor.pathActivity.subscribe(listener)
  }

  rootDirectory(): BrowseDirectory {
    return Object.freeze({
      id: this.descriptor.syntheticRoot.slice(),
      idText: this.descriptor.syntheticRootId,
      path: Object.freeze([]),
      ancestry: Object.freeze([this.descriptor.syntheticRootId]),
    })
  }

  childDirectory(parent: BrowseDirectory, entry: CatalogEntry): BrowseDirectory {
    if (entry.kind !== 'directory') throw new TypeError('Catalog entry is not a directory')
    if (parent.ancestry.includes(entry.idText)) {
      throw new BrowseNavigationError('Catalog path contains an ancestor identity cycle')
    }
    let path: readonly string[]
    try {
      // Navigation and transfer discovery share one prospective-path admission.
      // Checking before I/O keeps an over-depth or over-byte route unpublished.
      path = snapshotCatalogPath([...parent.path, entry.name])
    } catch (error) {
      throw new BrowseNavigationError('Catalog path exceeds portable path admission', {
        cause: error,
      })
    }
    return Object.freeze({
      id: entry.id.slice(),
      idText: entry.idText,
      path,
      ancestry: Object.freeze([...parent.ancestry, entry.idText]),
    })
  }

  subscribeCatalogScanProgress(listener: CatalogScanProgressListener): () => void {
    return this.#catalog.subscribeScanProgress(listener)
  }

  async page(
    directory: BrowseDirectory,
    pageIndex: number,
    options: {
      readonly signal?: AbortSignal
      readonly explicitRetry?: boolean
      readonly prefetchNext?: boolean
    } = {},
  ): Promise<BrowsePage> {
    const { signal, explicitRetry = false, prefetchNext = false } = options
    const cancelReason = new DOMException('A newer browse request replaced this one', 'AbortError')
    const prefetchGeneration = prefetchNext ? ++this.#prefetchGeneration : 0
    const previousPrefetch = prefetchNext ? this.#takePrefetch() : undefined
    if (explicitRetry) {
      previousPrefetch?.abort(cancelReason)
    }
    let pending: Promise<CatalogPage>
    try {
      pending = this.#catalog.browsePage(directory.id, pageIndex, {
        ...(signal === undefined ? {} : { signal }),
        ...(explicitRetry ? { explicitRetry: true } : {}),
      })
    } finally {
      if (!explicitRetry) {
        // Release the prior prefetch handle AFTER browsePage synchronously
        // attaches to any matching in-flight step so an in-flight prefetch
        // seamlessly transfers ownership to `signal`, while an unrelated
        // prefetch aborts immediately.
        previousPrefetch?.abort(cancelReason)
      }
    }
    const page = await pending
    if (
      prefetchNext &&
      prefetchGeneration === this.#prefetchGeneration &&
      this.#closeTask === undefined &&
      !signal?.aborted &&
      page.pageIndex + 1 < page.pageCount
    ) {
      this.#schedulePrefetch(directory, page.pageIndex + 1)
    }
    return Object.freeze({
      directory,
      pageIndex: page.pageIndex,
      pageCount: page.pageCount,
      omittedCount: page.omittedCount,
      entries: page.entries,
    })
  }

  peekCachedPage(
    directory: BrowseDirectory,
    pageIndex: number,
  ): BrowsePage | undefined {
    const page = this.#catalog.peekCachedPage(directory.id, pageIndex)
    if (page === undefined) return undefined
    return Object.freeze({
      directory,
      pageIndex: page.pageIndex,
      pageCount: page.pageCount,
      omittedCount: page.omittedCount,
      entries: page.entries,
    })
  }

  cancelPrefetch(reason: unknown = new DOMException('Browse prefetch cancelled', 'AbortError')): void {
    this.#prefetchGeneration += 1
    this.#takePrefetch()?.abort(reason)
  }

  #takePrefetch(): AbortController | undefined {
    const active = this.#prefetchController
    this.#prefetchController = undefined
    return active
  }

  #schedulePrefetch(directory: BrowseDirectory, pageIndex: number): void {
    this.#takePrefetch()?.abort(new DOMException('Superseded by newer page prefetch', 'AbortError'))
    const controller = new AbortController()
    this.#prefetchController = controller
    this.#catalog.prefetchPage(directory.id, pageIndex, { signal: controller.signal })
      .catch(() => undefined)
      .finally(() => {
        if (this.#prefetchController === controller) {
          this.#prefetchController = undefined
        }
      })
  }

  beginPreviewConnectivity(): ConnectivityActivation {
    return this.#supervisor.beginConnectivity('preview')
  }

  beginDownloadConnectivity(): ConnectivityActivation {
    return this.#supervisor.beginConnectivity('download')
  }

  get protocolSessionId(): string {
    return this.#supervisor.protocolSessionId
  }

  get protocolSessionIdentity(): ProtocolSessionIdentity {
    return this.#supervisor.protocolSessionIdentity
  }

  subscribeProtocolGeneration(listener: ProtocolGenerationListener): () => void {
    return this.#supervisor.subscribeProtocolGeneration(listener)
  }

  inspectSelection(
    selection: FrozenSelectionPolicy,
    signal: AbortSignal,
  ): Promise<SelectionShape> {
    return inspectSelectionShape(this.descriptor, this.#catalog, selection, signal)
  }

  createTransferJob(
    output: TransferOutputSession,
    connectivity: ConnectivityActivation,
    options: Partial<Pick<
      TransferJobOptions,
      'transferJobId' | 'onProgress' | 'onUncheckpointedWrite' | 'rootPath'
    >> & {
      readonly selection?: FrozenSelectionPolicy
    } = {},
  ): TransferJob {
    const content = this.#supervisor.content.forRoutes(connectivity.routes)
    const { selection = this.selection.snapshot(), ...jobOptions } = options
    return new TransferJob({
      descriptor: this.descriptor,
      catalog: this.#catalog,
      selection,
      revisions: content.revisions,
      broker: content.broker,
      lanes: content.lanes,
      output,
      ...jobOptions,
    })
  }

  preview(
    entry: CatalogEntry,
    connectivity: ConnectivityActivation,
    signal: AbortSignal,
  ): Promise<FilePreview> {
    const content = this.#supervisor.content.forRoutes(connectivity.routes)
    return FilePreview.open(entry, content.revisions, content.broker, signal)
  }

  automaticPhotoPreview(
    entry: CatalogEntry,
    connectivity: ConnectivityActivation,
    signal: AbortSignal,
  ): Promise<FilePreview> {
    const content = this.#supervisor.content.forRoutes(connectivity.routes)
    return FilePreview.openAutomaticPhoto(entry, content.revisions, content.broker, signal)
  }

  close(): Promise<void> {
    this.#closeTask ??= this.#close()
    return this.#closeTask
  }

  async #close(): Promise<void> {
    const failures: unknown[] = []
    try {
      this.report?.close()
    } catch (error) {
      failures.push(error)
    }
    try {
      this.cancelPrefetch(new DOMException('Joined share closed', 'AbortError'))
      this.#catalog.close()
    } catch (error) {
      failures.push(error)
    }
    const results = await Promise.allSettled([this.#supervisor.close()])
    for (const result of results) {
      if (result.status === 'rejected') failures.push(result.reason)
    }
    if (failures.length > 0) throw new AggregateError(failures, 'Closing the joined share failed')
  }
}

export interface BrowserJoinOptions extends InitialJoinOptions {
  /**
   * Called once relay resolution produces a per-share report tracker.
   * Returning true transfers failure-path cleanup ownership to the caller
   * unless the join signal is aborted; successful joins transfer ownership
   * to the returned JoinedBrowserShare.
   */
  readonly onReport?: (report: ShareReport) => boolean
}

export interface BrowserReceiverGatewayOptions {
  readonly network?: Pick<BuiltinNetwork, 'resolve' | 'icePool'>
  readonly relayBases?: readonly string[]
  readonly policy?: ConnectivityPolicy
  readonly offersFactory?: () => OfferChannelFactory
  readonly nativePeerUsable?: () => boolean
  readonly protocolTrace?: ProtocolTraceSource
  readonly connectivityTrace?: ConnectivityTraceSource
  readonly peerRecovery?: PeerRecoveryDependencies
  readonly onBlockDispatched?: (observation: BlockDispatchObservation) => void
  readonly onBlockFetched?: (observation: BlockRouteObservation) => void
  readonly onContentLaneAdmitted?: (observation: ContentLaneAdmissionObservation) => void
  readonly onContentLaneDetached?: (observation: ContentLaneDetachmentObservation) => void
}

export class BrowserReceiverGateway {
  readonly #network: Pick<BuiltinNetwork, 'resolve' | 'icePool'>
  readonly #relayBases: readonly string[] | undefined
  readonly #policy: ConnectivityPolicy
  readonly #offersFactory: (() => OfferChannelFactory) | undefined
  readonly #nativePeerUsable: (() => boolean) | undefined
  readonly #protocolTrace: ProtocolTraceSource | undefined
  readonly #connectivityTrace: ConnectivityTraceSource | undefined
  readonly #peerRecovery: PeerRecoveryDependencies | undefined
  readonly #onBlockDispatched: ((observation: BlockDispatchObservation) => void) | undefined
  readonly #onBlockFetched: ((observation: BlockRouteObservation) => void) | undefined
  readonly #onContentLaneAdmitted: (
    (observation: ContentLaneAdmissionObservation) => void
  ) | undefined
  readonly #onContentLaneDetached: (
    (observation: ContentLaneDetachmentObservation) => void
  ) | undefined

  constructor(options: BrowserReceiverGatewayOptions = {}) {
    this.#network = options.network ?? new BuiltinNetwork()
    this.#relayBases = options.relayBases === undefined ? undefined : receiverRelayBases(options.relayBases)
    this.#policy = options.policy ?? 'auto'
    this.#offersFactory = options.offersFactory
    this.#nativePeerUsable = options.nativePeerUsable
    this.#protocolTrace = options.protocolTrace
    this.#connectivityTrace = options.connectivityTrace
    this.#peerRecovery = { ...options.peerRecovery, endpoints: options.peerRecovery?.endpoints ?? this.#network.icePool }
    this.#onBlockDispatched = options.onBlockDispatched
    this.#onBlockFetched = options.onBlockFetched
    this.#onContentLaneAdmitted = options.onContentLaneAdmitted
    this.#onContentLaneDetached = options.onContentLaneDetached
  }

  async join(input: string, pageUrl: string, signal?: AbortSignal, recovery: BrowserJoinOptions = {}): Promise<JoinedBrowserShare> {
    signal?.throwIfAborted()
    let capability: Suite02CapabilityLink | undefined
    let report: ShareReport | undefined
    let reportAdopted = false
    let relay: RelayReceiverConnection | undefined
    let session: ReceiverSessionRuntime | undefined
    let catalog: CatalogClient | undefined
    let supervisor: ReceiverReconnectSupervisor | undefined
    let sessionFactory: BrowserSessionFactory | undefined
    try {
      capability = await capabilityFromInput(input, pageUrl)
      signal?.throwIfAborted()
      const resolved = this.#resolveRelays(capability, recovery.onReport)
      report = resolved.report
      reportAdopted = resolved.reportAdopted
      const initial = await joinBrowserRelays(resolved.relayBases, capability,
        signal ?? new AbortController().signal, this.#protocolTrace, recovery)
      relay = initial.relay
      session = initial.session
      const descriptor = initial.descriptor
      signal?.throwIfAborted()
      const recoveryIdentity = [
        capability.shareId,
        encodeBase64Url(capability.pkHash),
        descriptor.shareInstanceId,
      ].join('.')
      sessionFactory = new BrowserSessionFactory({
        relayRecovery: initial.relayRecovery,
        capability,
        descriptor,
        descriptorObject: relay.descriptorObject,
        ...(this.#protocolTrace === undefined ? {} : { protocolTrace: this.#protocolTrace }),
      })
      supervisor = new ReceiverReconnectSupervisor({
        descriptor,
        initial,
        policy: this.#policy,
        sessionFactory,
        ...(recovery.clock === undefined ? {} : { clock: recovery.clock }),
        ...(this.#protocolTrace === undefined ? {} : { protocolTrace: this.#protocolTrace }),
        ...gatewayConnectivityOptions(
          this.#offersFactory,
          this.#nativePeerUsable,
          this.#connectivityTrace,
          this.#peerRecovery,
          this.#onBlockDispatched,
          this.#onBlockFetched,
          this.#onContentLaneAdmitted,
          this.#onContentLaneDetached,
        ),
      })
      catalog = new CatalogClient({
        descriptor,
        operations: supervisor.catalogOperations,
      })
      signal?.throwIfAborted()
      return new JoinedBrowserShare({
        descriptor,
        supervisor,
        catalog,
        recoveryIdentity,
        ...(report === undefined ? {} : { report }),
      })
    } catch (error) {
      await cleanupFailedJoin({
        report: !reportAdopted || signal?.aborted ? report : undefined,
        catalog,
        supervisor,
        session,
        relay,
        sessionFactory,
      })
      throw error
    } finally {
      capability?.readSecret.fill(0)
    }
  }

  #resolveRelays(
    capability: Suite02CapabilityLink,
    onReport?: BrowserJoinOptions['onReport'],
  ): {
    readonly relayBases: RelayCandidateSource
    readonly report: ShareReport | undefined
    readonly reportAdopted: boolean
  } {
    if (this.#relayBases !== undefined) {
      return { relayBases: this.#relayBases, report: undefined, reportAdopted: false }
    }
    const resolved = this.#network.resolve(capability)
    const reportAdopted = resolved.report !== undefined && onReport?.(resolved.report) === true
    return { relayBases: resolved.candidates, report: resolved.report, reportAdopted }
  }
}

async function cleanupFailedJoin(resources: {
  readonly report: ShareReport | undefined
  readonly catalog: CatalogClient | undefined
  readonly supervisor: ReceiverReconnectSupervisor | undefined
  readonly session: ReceiverSessionRuntime | undefined
  readonly relay: RelayReceiverConnection | undefined
  readonly sessionFactory: BrowserSessionFactory | undefined
}): Promise<void> {
  try {
    resources.report?.close()
  } catch {
    // The join failure remains the actionable cause; cleanup continues below.
  }
  try {
    resources.catalog?.close()
  } catch {
    // The join failure remains the actionable cause; all other resources are
    // still closed below so a failed storage close cannot interrupt cleanup.
  }
  await Promise.allSettled([
    ...(resources.supervisor === undefined ? [] : [resources.supervisor.close()]),
    ...(resources.supervisor !== undefined || resources.session === undefined ? [] : [resources.session.close()]),
    ...(resources.supervisor !== undefined || resources.relay === undefined ? [] : [resources.relay.close()]),
  ])
  if (resources.supervisor === undefined) resources.sessionFactory?.close()
}

function gatewayConnectivityOptions(
  offersFactory: (() => OfferChannelFactory) | undefined,
  nativePeerUsable: (() => boolean) | undefined,
  connectivityTrace: ConnectivityTraceSource | undefined,
  peerRecovery: PeerRecoveryDependencies | undefined,
  onBlockDispatched: ((observation: BlockDispatchObservation) => void) | undefined,
  onBlockFetched: ((observation: BlockRouteObservation) => void) | undefined,
  onContentLaneAdmitted:
    ((observation: ContentLaneAdmissionObservation) => void) | undefined,
  onContentLaneDetached:
    ((observation: ContentLaneDetachmentObservation) => void) | undefined,
) {
  return {
    ...(offersFactory === undefined ? {} : { offersFactory }),
    ...(nativePeerUsable === undefined ? {} : { nativePeerUsable }),
    ...(connectivityTrace === undefined ? {} : { connectivityTrace }),
    ...(peerRecovery === undefined ? {} : { peerRecovery }),
    ...(onBlockDispatched === undefined ? {} : { onBlockDispatched }),
    ...(onBlockFetched === undefined ? {} : { onBlockFetched }),
    ...(onContentLaneAdmitted === undefined ? {} : { onContentLaneAdmitted }),
    ...(onContentLaneDetached === undefined ? {} : { onContentLaneDetached }),
  }
}
