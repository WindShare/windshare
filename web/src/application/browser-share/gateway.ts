import { BuiltinNetwork } from '../network/builtin'
import {
  CatalogClient,
  type CatalogScanProgressListener,
} from '../../catalog/client'
import {
  MemoryCatalogPageStore,
  type CatalogPageStore,
} from '../../catalog/page-store'
import { type CatalogEntry, type CatalogPage, type ShareDescriptor } from '../../catalog/records'
import { decodePreloadedRootPage, seedPreloadedRootPage } from '../../catalog/root-preload'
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
import { encodeBase64Url } from '../../crypto/bytes'
import { BrowserSessionFactory } from '../../receiver/session-factory'
import { joinBrowserRelays } from '../../receiver/browser-join'
import { confirmedShareEnd } from '../../receiver/recovery-failure'
import type { RecoveryScope, ShareStopEvidence } from '../../transfer/recovery-scope'
import { LinkRecovery, type ReceiverNetwork } from './link-recovery'
import type { InitialJoinOptions, InitialJoinState } from '../../receiver/initial-join'
import { receiverRelayBases, RelayCandidates } from '../../receiver/relay-selection/candidates'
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

export interface BrowseEntryMatch {
  readonly entry: CatalogEntry
  readonly page: BrowsePage
}

export interface BrowseSession {
  page(
    directory: BrowseDirectory,
    pageIndex: number,
    options?: {
      readonly signal?: AbortSignal
      readonly explicitRetry?: boolean
    },
  ): Promise<BrowsePage>
  peekCachedPage(
    directory: BrowseDirectory,
    pageIndex: number,
  ): BrowsePage | undefined
  cancel(reason?: unknown): void
}

export class BrowseNavigationError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'BrowseNavigationError'
  }
}

export type StoppedShare = { readonly evidence: ShareStopEvidence } & (
  | { readonly descriptor: Pick<ShareDescriptor, 'shareInstanceId' | 'syntheticRootId'>; readonly scope: RecoveryScope | undefined }
  | { readonly descriptor?: never; readonly scope: RecoveryScope }
)

type ShareStopListener = (stop: StoppedShare) => void

export class JoinedBrowserShare {
  readonly descriptor: ShareDescriptor
  readonly publicShareId: string
  readonly recoveryIdentity: string
  readonly recoveryScope: RecoveryScope | undefined
  readonly #linkRecovery: LinkRecovery | undefined

  get stopScope(): RecoveryScope | undefined { return this.#linkRecovery?.confirmed ?? this.recoveryScope }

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
  #closeTask: Promise<void> | undefined

  constructor(options: {
    readonly descriptor: ShareDescriptor
    readonly supervisor: ReceiverReconnectSupervisor
    readonly catalog: CatalogClient
    readonly publicShareId: string
    readonly senderKeyHash: Uint8Array
    readonly recoveryScope?: RecoveryScope
    readonly linkRecovery?: LinkRecovery
    readonly onStopped?: ShareStopListener
  }) {
    this.descriptor = options.descriptor
    this.publicShareId = options.publicShareId
    this.recoveryScope = options.recoveryScope
    this.#linkRecovery = options.linkRecovery
    this.recoveryIdentity = [
      this.publicShareId,
      encodeBase64Url(options.senderKeyHash),
      this.descriptor.shareInstanceId,
    ].join('.')
    this.#supervisor = options.supervisor
    this.#catalog = options.catalog

    // The supervisor replays stops that raced setup and drops this listener on close.
    // A parked share still owns its checkpoints even while another link is opening.
    const { onStopped, descriptor } = options
    if (onStopped) this.subscribeConnection(connection => {
      if (connection.kind === 'ended' && connection.reason !== 'share-replaced') {
        onStopped({ descriptor, scope: this.stopScope, evidence: connection.reason })
      }
    })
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

  async findEntry(
    directory: BrowseDirectory,
    name: string,
    options: {
      readonly signal?: AbortSignal
      readonly explicitRetry?: boolean
    } = {},
  ): Promise<BrowseEntryMatch | undefined> {
    const match = await this.#catalog.findEntry(directory.id, name, options)
    if (match === undefined) return undefined
    return Object.freeze({
      entry: match.entry,
      page: freezeBrowsePage(directory, match.page),
    })
  }

  createBrowseSession(): BrowseSession {
    const session = this.#catalog.createBrowseSession()
    return {
      page: async (directory, pageIndex, options = {}) => {
        const page = await session.browsePage(directory.id, pageIndex, options)
        return freezeBrowsePage(directory, page)
      },
      peekCachedPage: (directory, pageIndex) => {
        const page = session.peekCachedPage(directory.id, pageIndex)
        return page === undefined ? undefined : freezeBrowsePage(directory, page)
      },
      cancel: (reason) => {
        session.cancel(reason)
      },
    }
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
      'checkpointScopes' | 'transferJobId' | 'onProgress' | 'onPipelineDrained' |
      'onUncheckpointedWrite' | 'rootPath' | 'discoveryPathHints'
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

export interface BrowserJoinProgress {
  readonly publicShareId: string
  readonly join: InitialJoinState
}

interface BrowserJoinOptions extends Omit<InitialJoinOptions, 'onState'> {
  readonly onState?: (progress: BrowserJoinProgress) => void
  readonly onStopped?: ShareStopListener
}

export interface BrowserReceiverGatewayOptions {
  readonly network?: ReceiverNetwork
  readonly relayBases?: readonly string[]
  readonly policy?: ConnectivityPolicy
  readonly createCatalogStore?: () => CatalogPageStore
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
  readonly #network: ReceiverNetwork
  readonly #relayBases: readonly string[] | undefined
  readonly #policy: ConnectivityPolicy
  readonly #createCatalogStore: () => CatalogPageStore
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
    this.#createCatalogStore = options.createCatalogStore ?? (() => new MemoryCatalogPageStore())
    this.#offersFactory = options.offersFactory
    this.#nativePeerUsable = options.nativePeerUsable
    this.#protocolTrace = options.protocolTrace
    this.#connectivityTrace = options.connectivityTrace
    this.#peerRecovery = options.peerRecovery
    this.#onBlockDispatched = options.onBlockDispatched
    this.#onBlockFetched = options.onBlockFetched
    this.#onContentLaneAdmitted = options.onContentLaneAdmitted
    this.#onContentLaneDetached = options.onContentLaneDetached
  }

  async join(
    copyForJoin: () => Promise<Suite02CapabilityLink>,
    signal?: AbortSignal,
    recovery: BrowserJoinOptions = {},
  ): Promise<JoinedBrowserShare> {
    signal?.throwIfAborted()
    const capability = await copyForJoin()
    // A document can be frozen before a cancelled handshake settles.
    const eraseJoinKey = () => { capability.readSecret.fill(0) }
    signal?.addEventListener('abort', eraseJoinKey, { once: true })
    let relay: RelayReceiverConnection | undefined
    let session: ReceiverSessionRuntime | undefined
    let catalog: CatalogClient | undefined
    let store: CatalogPageStore | undefined
    let supervisor: ReceiverReconnectSupervisor | undefined
    let sessionFactory: BrowserSessionFactory | undefined
    try {
      signal?.throwIfAborted()
      const publicShareId = capability.shareId
      const { relayBases, linkRecovery } = this.#resolveRelays(capability)
      const peerRecovery = this.#policy === 'relay-only' || this.#peerRecovery?.endpoints !== undefined
        ? this.#peerRecovery
        : { ...this.#peerRecovery, endpoints: this.#network.iceEndpoints() }
      const { onStopped, ...initialJoin } = recovery
      const initial = await joinBrowserRelays({
        ...initialJoin,
        // Only the verified public ID belongs in connection details, even for separate-key opens.
        onState: join => recovery.onState?.({ publicShareId, join }),
        relayBases,
        capability,
        signal: signal ?? new AbortController().signal,
        decodeRootPreload: decodePreloadedRootPage,
        ...(this.#protocolTrace === undefined ? {} : { protocolTrace: this.#protocolTrace }),
      }).catch(async (error: unknown) => {
        await reportInitialStop(error, linkRecovery, capability, onStopped, signal)
        throw error
      })
      relay = initial.relay
      session = initial.session
      const descriptor = initial.descriptor
      signal?.throwIfAborted()
      // Create and seed the share's catalog store once after handshake selection
      // wins so local storage or budget failures never trigger relay retries or
      // masquerade as remote catalog_invalid protocol rejections.
      store = this.#createCatalogStore()
      if (initial.preloadedRoot !== undefined) {
        seedPreloadedRootPage(store, descriptor, initial.preloadedRoot, signal)
      }
      signal?.throwIfAborted()
      sessionFactory = new BrowserSessionFactory({
        relayRecovery: initial.relayRecovery,
        onRelaysStopped: linkRecovery.confirmRelays,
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
          peerRecovery,
          this.#onBlockDispatched,
          this.#onBlockFetched,
          this.#onContentLaneAdmitted,
          this.#onContentLaneDetached,
        ),
      })
      catalog = new CatalogClient({
        descriptor,
        operations: supervisor.catalogOperations,
        store,
      })
      const recoveryScope = await linkRecovery.original
      signal?.throwIfAborted()
      return new JoinedBrowserShare({
        descriptor,
        linkRecovery,
        ...(recoveryScope === undefined ? {} : { recoveryScope }),
        ...(onStopped === undefined ? {} : { onStopped }),
        supervisor,
        catalog,
        publicShareId,
        senderKeyHash: capability.pkHash,
      })
    } catch (error) {
      eraseJoinKey()
      await cleanupFailedJoin({
        catalog,
        store,
        supervisor,
        session,
        relay,
        sessionFactory,
      })
      throw error
    } finally {
      signal?.removeEventListener('abort', eraseJoinKey)
      eraseJoinKey()
    }
  }

  #resolveRelays(capability: Suite02CapabilityLink): {
    relayBases: RelayCandidates; linkRecovery: LinkRecovery
  } {
    // Snapshot the hints used for this race before alias expansion. Derivation runs
    // alongside the handshake and cannot prevent admission if local crypto fails.
    const hints = this.#relayBases === undefined ? capability : { ...capability, relays: this.#relayBases, nodeAliases: [] }
    const relayBases = this.#relayBases === undefined ? this.#network.resolve(capability) : new RelayCandidates(this.#relayBases)
    return { relayBases, linkRecovery: new LinkRecovery(hints, relayBases, this.#network) }
  }
}

async function reportInitialStop(
  error: unknown, recovery: LinkRecovery, capability: Suite02CapabilityLink,
  onStopped: ShareStopListener | undefined, signal?: AbortSignal,
): Promise<void> {
  const evidence = confirmedShareEnd(error)
  if (!onStopped || evidence === null || evidence === 'share-replaced') return
  if (evidence === 'all-relays-stopped') {
    try { await recovery.confirmRelays(capability) } catch { /* Original hints remain usable. */ }
  }
  const scope = recovery.confirmed ?? await recovery.original
  if (!scope || signal?.aborted) return
  try { onStopped({ evidence, scope }) } catch { /* Local cleanup cannot replace the join failure. */ }
}

function freezeBrowsePage(directory: BrowseDirectory, page: CatalogPage): BrowsePage {
  return Object.freeze({
    directory,
    pageIndex: page.pageIndex,
    pageCount: page.pageCount,
    omittedCount: page.omittedCount,
    entries: page.entries,
  })
}

async function cleanupFailedJoin(resources: {
  readonly catalog: CatalogClient | undefined
  readonly store: CatalogPageStore | undefined
  readonly supervisor: ReceiverReconnectSupervisor | undefined
  readonly session: ReceiverSessionRuntime | undefined
  readonly relay: RelayReceiverConnection | undefined
  readonly sessionFactory: BrowserSessionFactory | undefined
}): Promise<void> {
  try {
    (resources.catalog ?? resources.store)?.close()
  } catch {
    // The join failure remains the actionable cause; all other resources are
    // still closed below so a failed storage close cannot interrupt cleanup.
  }
  if (resources.supervisor === undefined) resources.sessionFactory?.close()
  await Promise.allSettled([
    ...(resources.supervisor === undefined ? [] : [resources.supervisor.close()]),
    ...(resources.supervisor !== undefined || resources.session === undefined ? [] : [resources.session.close()]),
    ...(resources.supervisor !== undefined || resources.relay === undefined ? [] : [resources.relay.close()]),
  ])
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
