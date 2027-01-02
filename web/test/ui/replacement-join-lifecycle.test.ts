import { afterEach, describe, expect, it, vi } from 'vitest'
import type {
  BrowseDirectory,
  BrowsePage,
  BrowserReceiverGateway,
  BrowseSession,
  JoinedBrowserShare,
} from '../../src/application/browser-share/gateway'
import type { ReceiveWindowPort } from '../../src/application/receive/coordinator'
import type { CatalogEntry } from '../../src/catalog/records'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import * as outputContract from '../../src/output/backends/contract'
import { ReceiverConnectionState } from '../../src/receiver/connection-state'
import { RELAY_ERROR } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import type { ReceiverSurfaceState } from '../../src/document/owner'
import { ReceiverController } from '../../src/ui/controller'
import { createMockDownloadWindow } from '../output/opfs-fixture'
import {
  deferred,
  diagnosticImageJoined,
  entry as photoEntry,
  identity,
  identityText,
  turn,
  waitForController,
} from './v2-preview-fixture'

const PAGE_URL = 'https://windshare.example/'

function shareId(link: string): string { return new URL(link).pathname.slice('/s/'.length) }

type CopyForJoin = Parameters<BrowserReceiverGateway['join']>[0]

async function joinedId(copy: CopyForJoin) {
  const capability = await copy()
  capability.readSecret.fill(0)
  return capability.shareId
}

async function makeShareLink(seed: number): Promise<string> {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(seed), new Uint8Array(16).fill(seed))
  return `${PAGE_URL}s/${key.shareId}?r=relay.invalid#${key.encoded}`
}

function stubPortableOutput() {
  vi.spyOn(outputContract, 'probeBrowserOutputCapabilities').mockResolvedValue(Object.freeze({
    indexedDb: false, directoryPicker: 'unavailable', opfs: false, portable: true, availableStorageBytes: null,
  }))
  const { windowPort } = createMockDownloadWindow()
  return windowPort as unknown as ReceiveWindowPort
}

function makeDirectory(first: number, idText: string, path: readonly string[], ancestry: readonly string[]): BrowseDirectory {
  return Object.freeze({
    id: identity(first),
    idText,
    path: Object.freeze([...path]),
    ancestry: Object.freeze([...ancestry]),
  })
}

function makeMultiPageShare(seed: number) {
  const rootId = identityText(seed + 100)
  const folderEntry: CatalogEntry = Object.freeze({
    kind: 'directory',
    id: identity(seed + 101),
    idText: identityText(seed + 101),
    name: 'Docs',
  })
  const firstFile: CatalogEntry = Object.freeze({
    kind: 'file',
    id: identity(seed + 102),
    idText: identityText(seed + 102),
    name: 'readme.txt',
    expectedSize: 128n,
  })
  const nestedFile: CatalogEntry = Object.freeze({
    kind: 'file',
    id: identity(seed + 103),
    idText: identityText(seed + 103),
    name: 'spec.pdf',
    expectedSize: 512n,
  })
  const root = makeDirectory(seed + 100, rootId, [], [rootId])
  let closes = 0
  let inspectCalls = 0
  const connection = new ReceiverConnectionState()
  const share = {
    publicShareId: identityText(seed),
    descriptor: {
      shareInstance: identity(seed),
      shareInstanceId: identityText(seed),
      syntheticRoot: identity(seed + 100),
      syntheticRootId: rootId,
    },
    recoveryIdentity: `multi.${seed}`,
    protocolSessionId: identityText(seed + 50),
    protocolSessionIdentity: identityText(seed + 50),
    selection: new SelectionPolicy(true),
    replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
    rootDirectory: () => root,
    childDirectory: (parent: BrowseDirectory, child: CatalogEntry): BrowseDirectory => {
      if (child.kind !== 'directory') throw new TypeError('not a directory')
      return Object.freeze({
        id: child.id,
        idText: child.idText,
        path: Object.freeze([...parent.path, child.name]),
        ancestry: Object.freeze([...parent.ancestry, child.idText]),
      })
    },
    page: async (directory: BrowseDirectory, pageIndex: number): Promise<BrowsePage> => {
      if (directory.idText === rootId) {
        return Object.freeze({
          directory,
          pageIndex,
          pageCount: 2,
          omittedCount: 1n,
          entries: Object.freeze([folderEntry, firstFile]),
        })
      }
      return Object.freeze({
        directory,
        pageIndex,
        pageCount: 2,
        omittedCount: 2n,
        entries: Object.freeze([nestedFile]),
      })
    },
    createBrowseSession(this: Pick<BrowseSession, 'page'>) {
      return {
        page: (directory: BrowseDirectory, pageIndex: number, options?: { readonly signal?: AbortSignal; readonly explicitRetry?: boolean }) =>
          this.page(directory, pageIndex, options),
        peekCachedPage: () => undefined,
        cancel: () => undefined,
      }
    },
    inspectSelection: async () => {
      inspectCalls += 1
      return Object.freeze({
        kind: 'single-file' as const,
        file: nestedFile,
        sourcePath: Object.freeze(['Docs', nestedFile.name]),
        exactBytes: nestedFile.expectedSize,
      })
    },
    subscribeCatalogScanProgress: () => () => undefined,
    subscribePathActivity: () => () => undefined,
    subscribeConnection: connection.subscribe.bind(connection),
    subscribeProtocolGeneration: () => () => undefined,
    beginDownloadConnectivity: () => ({ routes: [], close: vi.fn() }),
    createTransferJob: () => ({
      pause: vi.fn(),
      stop: vi.fn(),
      detach: vi.fn(),
      run: () => new Promise(() => undefined),
    }),
    close: async () => { closes += 1 },
  } as unknown as JoinedBrowserShare
  return {
    share,
    connection,
    folderEntry,
    nestedFile,
    get closes() { return closes },
    get inspectCalls() { return inspectCalls },
  }
}

function makeSinglePhotoShare(seed: number) {
  const rootId = identityText(seed + 100)
  const root = makeDirectory(seed + 100, rootId, [], [rootId])
  const preview = diagnosticImageJoined()
  const previewSpy = vi.fn(() => preview.preview())
  const share = {
    descriptor: {
      shareInstance: identity(seed),
      shareInstanceId: identityText(seed),
      syntheticRoot: identity(seed + 100),
      syntheticRootId: rootId,
    },
    recoveryIdentity: `photo.${seed}`,
    protocolSessionId: identityText(seed + 50),
    protocolSessionIdentity: identityText(seed + 50),
    selection: new SelectionPolicy(true),
    replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
    rootDirectory: () => root,
    page: async (directory: BrowseDirectory): Promise<BrowsePage> => Object.freeze({
      directory,
      pageIndex: 0,
      pageCount: 1,
      omittedCount: 0n,
      entries: Object.freeze([photoEntry]),
    }),
    createBrowseSession(this: Pick<BrowseSession, 'page'>) {
      return {
        page: (directory: BrowseDirectory, pageIndex: number, options?: { readonly signal?: AbortSignal; readonly explicitRetry?: boolean }) =>
          this.page(directory, pageIndex, options),
        peekCachedPage: () => undefined,
        cancel: () => undefined,
      }
    },
    inspectSelection: async () => Object.freeze({
      kind: 'single-file' as const,
      file: photoEntry,
      sourcePath: Object.freeze([photoEntry.name]),
      exactBytes: photoEntry.expectedSize,
    }),
    subscribeCatalogScanProgress: () => () => undefined,
    subscribePathActivity: () => () => undefined,
    subscribeConnection: (listener: (value: { kind: 'connected' }) => void) => {
      listener({ kind: 'connected' })
      return () => undefined
    },
    subscribeProtocolGeneration: () => () => undefined,
    beginPreviewConnectivity: preview.beginPreviewConnectivity,
    automaticPhotoPreview: previewSpy,
    preview: previewSpy,
    close: async () => undefined,
  } as unknown as JoinedBrowserShare
  return { share, previewSpy }
}

describe('ReceiverController replacement join lifecycle', () => {
  afterEach(() => vi.restoreAllMocks())

  it('clears breadcrumbs and paging during replacement join and restores share A with ready offers on failure', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(21)
    const linkB = await makeShareLink(22)
    const linkC = await makeShareLink(23)
    const shareA = makeMultiPageShare(21)
    const pendingB = deferred<JoinedBrowserShare>()
    const pendingC = deferred<JoinedBrowserShare>()
    let joinCStarted!: () => void
    const enteredC = new Promise<void>(resolve => { joinCStarted = resolve })
    const gateway = {
      join: vi.fn<BrowserReceiverGateway['join']>(async (copy, _signal, options) => {
        const input = await joinedId(copy)
        if (input === shareId(linkA)) return shareA.share
        options?.onState?.({ publicShareId: input, join: { kind: 'connecting', mode: 'initial' } })
        if (input === shareId(linkB)) return await pendingB.promise
        if (input === shareId(linkC)) {
          joinCStarted()
          return await pendingC.promise
        }
        throw new Error('unexpected link')
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'browsing' && s.output.offers?.kind === 'ready')

    controller.openDirectory(shareA.folderEntry.idText)
    await waitForController(controller, s => s.breadcrumbs.length === 2 && s.output.offers?.kind === 'ready')
    controller.showPage(1)
    await waitForController(controller, s => s.pageIndex === 1)
    controller.toggleSelection(shareA.nestedFile.idText)
    await waitForController(controller, s => s.draft.mode === 'selection' && s.output.offers?.kind === 'ready')

    const inspectCountBeforeReplace = shareA.inspectCalls
    const revisions: ReturnType<typeof controller.getSnapshot>[] = []
    const unsubscribe = controller.subscribe(() => revisions.push(controller.getSnapshot()))

    // Start replacement join B: browsing fields and paging must clear so InitialJoinLoading is visible.
    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    const joining = await waitForController(controller, s => s.phase === 'joining')
    expect(joining.share).toBeNull()
    expect(joining.startAdmission.reason).toBe('connectFirst')
    expect(joining.breadcrumbs).toEqual([])
    expect(joining.rows).toEqual([])
    expect(joining.pageIndex).toBe(0)
    expect(joining.pageCount).toBe(0)
    expect(joining.omittedCount).toBe(0n)
    expect(joining.selectedVisibleFiles).toBe(0)
    expect(joining.selectedVisibleBytes).toBe(0n)
    expect(joining.directoryRetryable).toBe(false)
    expect(controller.presentation.task.getSnapshot().hasContent).toBe(false)
    expect(controller.presentation.surface.getSnapshot()).toBe('active')

    // Supersede B with C while still joining; Share A's suspended state must survive.
    controller.openLocation({ capabilityInput: linkC, pageUrl: PAGE_URL })
    await enteredC

    // Fail C with relay access denied: Share A must restore completely without blocking downloads.
    pendingC.reject(new RelayReceiverError('denied', {
      relayError: { code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0 },
    }))
    const restored = await waitForController(
      controller,
      s => s.phase === 'browsing' && s.output.offers?.kind === 'ready',
    )
    expect(shareA.closes).toBe(0)
    expect(shareA.inspectCalls).toBeGreaterThan(inspectCountBeforeReplace)
    expect(restored.connection).toEqual({ kind: 'connected' })
    expect(restored.share?.shareInstance).toBe(shareA.share.descriptor.shareInstanceId)
    expect(restored.breadcrumbs.map(crumb => crumb.name)).toEqual([null, 'Docs'])
    expect(restored.rows.map(row => row.id)).toEqual([shareA.nestedFile.idText])
    expect(restored.pageIndex).toBe(1)
    expect(restored.pageCount).toBe(2)
    expect(restored.omittedCount).toBe(2n)
    expect(restored.draft.mode).toBe('selection')
    expect(restored.selectedVisibleFiles).toBe(1)
    unsubscribe()
    expect(restored.publicShareId).toBe(shareA.share.publicShareId)
    expect(restored.error).toEqual({
      kind: 'share-switch-failed', attemptedShareId: shareId(linkC),
      cause: { kind: 'relayAccessDenied', detail: expect.any(String) },
    })
    for (const revision of revisions) {
      if (revision.joinSessionId === restored.joinSessionId) {
        expect(revision.share).toBe(restored.share)
        expect(revision.error).toBe(restored.error)
        expect(revision.startAdmission.allowed).toBe(true)
      } else {
        expect(revision.share).toBeNull()
        expect(revision.startAdmission.allowed).toBe(false)
      }
    }
    expect(restored.startAdmission.allowed).toBe(true)
    expect(controller.presentation.task.getSnapshot().hasContent).toBe(true)
    expect(controller.downloadFile(shareA.nestedFile.idText)).toEqual({ kind: 'started' })

    await controller.dispose()
  })

  it('restores a single-photo share identity, offers, and inline preview after a failed replacement', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(31)
    const linkB = await makeShareLink(32)
    const photoShare = makeSinglePhotoShare(31)
    const gateway = {
      join: async (copy: CopyForJoin) => {
        const input = await joinedId(copy)
        if (input === shareId(linkA)) return photoShare.share
        throw new Error('sender offline')
      },
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(
      controller,
      s => s.share?.kind === 'photo' && s.preview.state === 'image' && s.output.offers?.kind === 'ready',
    )

    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    const restored = await waitForController(
      controller,
      s => s.phase === 'browsing' && s.error !== null && s.preview.state === 'image' && s.output.offers?.kind === 'ready',
    )
    expect(restored.share?.kind).toBe('photo')
    expect(restored.error).toEqual({
      kind: 'share-switch-failed', attemptedShareId: null, cause: { kind: 'open', detail: 'sender offline' },
    })
    expect(photoShare.previewSpy).toHaveBeenCalledTimes(2)

    await controller.dispose()
  })

  it('restores share A cleanly on cancelJoin during replacement and stays idempotent on repeat cancel', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(41)
    const linkB = await makeShareLink(42)
    const shareA = makeMultiPageShare(41)
    let joinBSignal: AbortSignal | undefined
    let joinBStarted!: () => void
    const enteredB = new Promise<void>(resolve => { joinBStarted = resolve })
    const gateway = {
      join: vi.fn<BrowserReceiverGateway['join']>(async (copy, signal, options) => {
        const input = await joinedId(copy)
        if (input === shareId(linkA)) return shareA.share
        options?.onState?.({ publicShareId: shareId(linkB), join: { kind: 'paused', reason: 'unreachable' } })
        joinBSignal = signal
        joinBStarted()
        return await new Promise<JoinedBrowserShare>((_resolve, reject) => {
          signal?.addEventListener('abort', () => reject(signal.reason), { once: true })
        })
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'browsing' && s.output.offers?.kind === 'ready')

    const firstSession = controller.getSnapshot().joinSessionId
    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    await enteredB
    const pending = controller.presentation.connection.getSnapshot()
    expect(pending).toMatchObject({
      phase: 'joining', publicShareId: shareId(linkB), connection: { kind: 'idle', join: { kind: 'paused' } },
    })
    shareA.connection.reconnecting({ kind: 'connecting' })
    shareA.connection.connected()
    shareA.connection.reconnecting({ kind: 'connecting' })
    expect(controller.presentation.connection.getSnapshot()).toBe(pending)

    controller.cancelJoin()
    controller.cancelJoin()
    expect(joinBSignal?.aborted).toBe(true)

    const restored = await waitForController(
      controller,
      s => s.phase === 'browsing' && s.output.offers?.kind === 'ready',
    )
    expect(shareA.closes).toBe(0)
    expect(restored.error).toBeNull()
    expect(restored.joinSessionId).toBe(firstSession)
    expect(restored.publicShareId).toBe(shareA.share.publicShareId)
    expect(restored.connection.kind).toBe('reconnecting')
    shareA.connection.connected()
    expect(controller.getSnapshot().connection.kind).toBe('connected')
    expect(restored.share?.shareInstance).toBe(shareA.share.descriptor.shareInstanceId)
    expect(restored.breadcrumbs).toHaveLength(1)
    expect(restored.rows).toHaveLength(2)
    expect(restored.pageCount).toBe(2)

    await controller.dispose()
  })

  it('clears browsing fields and exits receiver surface when cancelling an initial join during root browse', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(51)
    const rootGate = deferred<BrowsePage>()
    let closed = false
    const rootId = identityText(151)
    const root = makeDirectory(151, rootId, [], [rootId])
    const uncommittedShare = {
      descriptor: {
        shareInstance: identity(51),
        shareInstanceId: identityText(51),
        syntheticRoot: identity(151),
        syntheticRootId: rootId,
      },
      recoveryIdentity: 'initial.51',
      protocolSessionId: identityText(101),
      protocolSessionIdentity: identityText(101),
      selection: new SelectionPolicy(true),
      replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
      rootDirectory: () => root,
      page: () => rootGate.promise,
      createBrowseSession: () => ({
        page: () => rootGate.promise,
        peekCachedPage: () => undefined,
        cancel: () => undefined,
      }),
      subscribeCatalogScanProgress: () => () => undefined,
      subscribePathActivity: () => () => undefined,
      subscribeConnection: (listener: (value: { kind: 'connected' }) => void) => {
        listener({ kind: 'connected' })
        return () => undefined
      },
      subscribeProtocolGeneration: () => () => undefined,
      close: async () => { closed = true },
    } as unknown as JoinedBrowserShare
    const gateway = {
      join: async () => uncommittedShare,
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.browse.kind === 'loading')

    controller.cancelJoin()
    const cancelled = controller.getSnapshot()
    expect(closed).toBe(true)
    expect(cancelled.phase).toBe('idle')
    expect(cancelled.idleReason).toBe('cancelled')
    expect(cancelled.replacementStatus).toBeNull()
    expect(cancelled.share).toBeNull()
    expect(cancelled.breadcrumbs).toEqual([])
    expect(cancelled.pageCount).toBe(0)
    expect(cancelled.omittedCount).toBe(0n)
    expect(controller.presentation.task.getSnapshot().hasContent).toBe(false)
    expect(controller.presentation.viewStage.getSnapshot()).toBe('idle')
    expect(controller.presentation.surface.getSnapshot()).toBe('cancelled')

    await controller.dispose()
  })

  it('publishes joining before awaiting async preview teardown and still gates dial and cancellation cleanly', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(55)
    const linkB = await makeShareLink(56)
    const linkC = await makeShareLink(57)
    const closeGates: ReturnType<typeof deferred<void>>[] = []
    const basePhoto = makeSinglePhotoShare(55)
    const previewBase = diagnosticImageJoined()
    const previewSpy = vi.fn(async () => {
      const session = await previewBase.preview()
      const gate = deferred<void>()
      closeGates.push(gate)
      return {
        ...session,
        close: () => gate.promise,
      }
    })
    const photoShare = {
      ...basePhoto.share,
      automaticPhotoPreview: previewSpy,
      preview: previewSpy,
    } as unknown as JoinedBrowserShare
    const joinedInputs: string[] = []
    const gateway = {
      join: vi.fn(async (copy: CopyForJoin, signal?: AbortSignal) => {
        const input = await joinedId(copy)
        joinedInputs.push(input)
        if (input === shareId(linkA)) return photoShare
        return await new Promise<JoinedBrowserShare>((_resolve, reject) => {
          signal?.addEventListener('abort', () => reject(signal.reason), { once: true })
        })
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(
      controller,
      s => s.share?.kind === 'photo' && s.preview.state === 'image' && s.output.offers?.kind === 'ready',
    )
    expect(closeGates).toHaveLength(1)

    // Replacement join B enters joining and clears preview while preview close is still pending,
    // without starting gateway.join(B) yet.
    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    const joiningB = await waitForController(controller, s => s.phase === 'joining')
    expect(joiningB.preview.state).toBe('idle')
    expect(joinedInputs).toEqual([shareId(linkA)])

    // Cancelling during pending preview close restores share A and prevents stale dial B.
    controller.cancelJoin()
    await waitForController(
      controller,
      s => s.phase === 'browsing' && s.share?.kind === 'photo' && s.preview.state === 'image',
    )
    closeGates[0]!.resolve(undefined)
    await turn()
    expect(joinedInputs).toEqual([shareId(linkA)])
    expect(closeGates).toHaveLength(2)

    // A non-cancelled replacement join C also enters joining immediately, then dials after close settles.
    controller.openLocation({ capabilityInput: linkC, pageUrl: PAGE_URL })
    const joiningC = await waitForController(controller, s => s.phase === 'joining')
    expect(joiningC.preview.state).toBe('idle')
    expect(joinedInputs).toEqual([shareId(linkA)])

    closeGates[1]!.resolve(undefined)
    await vi.waitFor(() => expect(joinedInputs).toEqual([shareId(linkA), shareId(linkC)]))

    await controller.dispose()
  })
})

describe('ReceiverController joining stage session identity and recovery', () => {
  afterEach(() => vi.restoreAllMocks())

  it('advances joinSessionId when a new share link supersedes an active initial join', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(61)
    const linkB = await makeShareLink(62)
    const pendingJoins: ReturnType<typeof deferred<JoinedBrowserShare>>[] = []
    const gateway = {
      join: vi.fn<BrowserReceiverGateway['join']>(async (copy, _signal, recovery) => {
        const gate = deferred<JoinedBrowserShare>()
        pendingJoins.push(gate)
        recovery?.onState?.({ publicShareId: await joinedId(copy), join: { kind: 'connecting', mode: 'initial' } })
        return gate.promise
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'joining' && s.connection.kind === 'idle' && s.connection.join !== undefined)
    const firstSessionId = controller.getSnapshot().joinSessionId
    expect(firstSessionId).toBeGreaterThan(0)
    expect(controller.presentation.connection.getSnapshot().joinSessionId).toBe(firstSessionId)

    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    await waitForController(controller, s =>
      s.phase === 'joining'
      && s.connection.kind === 'idle'
      && s.connection.join !== undefined
      && s.joinSessionId !== firstSessionId)
    const secondSessionId = controller.getSnapshot().joinSessionId
    expect(secondSessionId).toBeGreaterThan(firstSessionId)
    expect(controller.presentation.connection.getSnapshot().joinSessionId).toBe(secondSessionId)
    expect(pendingJoins).toHaveLength(2)

    await controller.dispose()
  })

  it('preserves joinSessionId and exposes reconnect recovery while initial root browse is still pending', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(63)
    const joinGate = deferred<JoinedBrowserShare>()
    const rootGate = deferred<BrowsePage>()
    const rootId = identityText(163)
    const root = makeDirectory(163, rootId, [], [rootId])
    let emitConnection: ((snapshot: import('../../src/receiver/connection-state').ReceiverConnectionSnapshot) => void) | undefined
    const reconnectSpy = vi.fn()
    const firstFile: CatalogEntry = Object.freeze({
      kind: 'file',
      id: identity(164),
      idText: identityText(164),
      name: 'notes.txt',
      expectedSize: 128n,
    })
    const secondFile: CatalogEntry = Object.freeze({
      kind: 'file',
      id: identity(165),
      idText: identityText(165),
      name: 'archive.zip',
      expectedSize: 256n,
    })
    const uncommittedShare = {
      descriptor: {
        shareInstance: identity(63),
        shareInstanceId: identityText(63),
        syntheticRoot: identity(163),
        syntheticRootId: rootId,
      },
      publicShareId: shareId(linkA),
      recoveryIdentity: 'initial.63',
      protocolSessionId: identityText(113),
      protocolSessionIdentity: identityText(113),
      selection: new SelectionPolicy(true),
      replaceSelection(this: { selection: SelectionPolicy }, next: SelectionPolicy) { this.selection = next },
      rootDirectory: () => root,
      page: () => rootGate.promise,
      createBrowseSession: () => ({
        page: () => rootGate.promise,
        peekCachedPage: () => undefined,
        cancel: () => undefined,
      }),
      subscribeCatalogScanProgress: () => () => undefined,
      subscribePathActivity: () => () => undefined,
      subscribeConnection: (listener: NonNullable<typeof emitConnection>) => {
        emitConnection = listener
        listener({ kind: 'connected' })
        return () => { emitConnection = undefined }
      },
      subscribeProtocolGeneration: () => () => undefined,
      requestReconnect: reconnectSpy,
      inspectSelection: async () => Object.freeze({
        kind: 'tree' as const,
        suggestedName: 'Shared files',
        rootPath: Object.freeze([]),
        knownFileCount: 2,
        knownDirectoryCount: 0,
        knownPathBytes: 16,
        knownBytes: 384n,
        complete: true,
      }),
      close: async () => undefined,
    } as unknown as JoinedBrowserShare
    const gateway = {
      join: vi.fn<BrowserReceiverGateway['join']>(async (copy, _signal, recovery) => {
        recovery?.onState?.({ publicShareId: await joinedId(copy), join: { kind: 'connecting', mode: 'initial' } })
        return joinGate.promise
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'joining' && s.connection.kind === 'idle' && s.connection.join !== undefined)
    const sessionId = controller.presentation.connection.getSnapshot().joinSessionId
    expect(sessionId).toBeGreaterThan(0)

    joinGate.resolve(uncommittedShare)
    await waitForController(controller, s => s.connection.kind === 'connected' && s.browse.kind === 'loading')
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(controller.presentation.connection.getSnapshot().joinSessionId).toBe(sessionId)

    const retryAt = Date.now() + 5_000
    emitConnection?.({ kind: 'reconnecting', activity: { kind: 'waiting', reason: 'backoff', retryAt } })
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(controller.presentation.connection.getSnapshot()).toMatchObject({
      joinSessionId: sessionId,
      connection: { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'backoff', retryAt } },
    })

    controller.requestReconnect()
    expect(reconnectSpy).toHaveBeenCalledTimes(1)

    emitConnection?.({ kind: 'connected' })
    rootGate.resolve(Object.freeze({
      directory: root,
      pageIndex: 0,
      pageCount: 1,
      omittedCount: 0n,
      entries: Object.freeze([firstFile, secondFile]),
    }))
    await waitForController(controller, s => s.phase === 'browsing' && s.share !== null)
    expect(controller.presentation.viewStage.getSnapshot()).toBe('workspace')

    await controller.dispose()
  })

  it('dismisses a terminal initial-join failure cleanly and stays a no-op while browsing a committed share', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(71)
    const linkB = await makeShareLink(72)
    let failInitialJoin = true
    const committedShare = makeMultiPageShare(72).share
    let joinCalls = 0
    const gateway = {
      join: async (copy: CopyForJoin) => {
        const input = await joinedId(copy)
        joinCalls += 1
        if (input === shareId(linkA) && failInitialJoin) {
          throw new RelayReceiverError('denied', {
            relayError: { code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0 },
          })
        }
        if (input === shareId(linkB)) throw new Error('replacement failed')
        return committedShare
      },
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'failed' && s.error !== null)
    expect(controller.getSnapshot().connection).toEqual({ kind: 'unavailable', reason: 'access-denied' })
    expect(controller.presentation.surface.getSnapshot()).toBe('active')

    controller.dismissJoinFailure()
    expect(controller.getSnapshot()).toMatchObject({
      phase: 'idle',
      idleReason: 'enter-another',
      replacementStatus: null,
      connection: { kind: 'idle' },
      share: null,
      error: null,
    })
    expect(controller.presentation.surface.getSnapshot()).toBe('enter-another')

    // Dismissing cleared navigation deduplication and terminal access-denied state, so retrying opens cleanly.
    failInitialJoin = false
    controller.openLocation({ capabilityInput: linkA, pageUrl: PAGE_URL })
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(controller.presentation.surface.getSnapshot()).toBe('active')
    await waitForController(controller, s => s.phase === 'browsing' && s.share !== null)
    expect(joinCalls).toBe(2)

    // A failed replacement restores the committed share with an error banner; dismissJoinFailure must not clear it.
    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'browsing' && s.error !== null)
    controller.dismissJoinFailure()
    expect(controller.getSnapshot().phase).toBe('browsing')
    expect(controller.getSnapshot().share).not.toBeNull()
    expect(controller.getSnapshot().error).not.toBeNull()
    expect(controller.presentation.surface.getSnapshot()).toBe('active')

    await controller.dispose()
  })
})

describe('ReceiverController viewStage and surface projections', () => {
  afterEach(() => vi.restoreAllMocks())

  it('isolates viewStage notifications to coarse stage transitions without firing on join ticks or path activity', async () => {
    const windowPort = stubPortableOutput()
    const linkA = await makeShareLink(81)
    const linkB = await makeShareLink(82)
    let emitPathActivity: ((activity: { lanes: readonly { laneId: number; laneEpoch: number; route: 'direct'; recentContent: boolean }[] }) => void) | undefined
    const baseShare = makeMultiPageShare(81)
    const shareA = {
      ...baseShare.share,
      subscribePathActivity: (listener: NonNullable<typeof emitPathActivity>) => {
        emitPathActivity = listener
        return () => { emitPathActivity = undefined }
      },
    } as unknown as JoinedBrowserShare
    let attempt = 0
    let firstJoinGate: ReturnType<typeof deferred<JoinedBrowserShare>> | undefined
    let firstJoinState: ((state: { kind: 'waiting'; mode: 'initial'; reason: 'unreachable'; delayMilliseconds: number; nextAttemptAt: number; cooldownUntil: number }) => void) | undefined
    const gateway = {
      join: vi.fn<BrowserReceiverGateway['join']>(async (copy, _signal, options) => {
        const input = await joinedId(copy)
        attempt += 1
        if (attempt === 1) {
          firstJoinGate = deferred<JoinedBrowserShare>()
          const { publicShareId } = shareA
          firstJoinState = join => options?.onState?.({ publicShareId, join })
          options?.onState?.({ publicShareId, join: { kind: 'connecting', mode: 'initial' } })
          return firstJoinGate.promise
        }
        if (input === shareId(linkA)) return Promise.resolve(shareA)
        return Promise.reject(new Error('replacement unavailable'))
      }),
    } as unknown as BrowserReceiverGateway

    const controller = new ReceiverController(gateway, { windowPort })
    expect(controller.presentation.viewStage.getSnapshot()).toBe('idle')
    expect(controller.presentation.surface.getSnapshot()).toBe('idle')
    const observedStages: string[] = []
    const observedSurface: ReceiverSurfaceState[] = []
    const unsubscribeStage = controller.presentation.viewStage.subscribe(() => {
      observedStages.push(controller.presentation.viewStage.getSnapshot())
    })
    const unsubscribeSurface = controller.presentation.surface.subscribe(() => {
      observedSurface.push(controller.presentation.surface.getSnapshot())
    })

    controller.initialize({ capabilityInput: linkA, pageUrl: PAGE_URL })
    // Entering joining must publish synchronously on an idle controller so DocumentOwner
    // transitions opening -> receiver atomically without an intermediate idle snapshot.
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(controller.presentation.surface.getSnapshot()).toBe('active')
    expect(observedStages).toEqual(['joining'])
    expect(observedSurface).toEqual(['active'])
    await waitForController(controller, s => s.phase === 'joining' && s.connection.kind === 'idle' && s.connection.join !== undefined)
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(observedStages).toEqual(['joining'])
    expect(observedSurface).toEqual(['active'])

    // Join-state countdown/wait updates stay inside the connection region and must not re-fire viewStage.
    firstJoinState?.({
      kind: 'waiting',
      mode: 'initial',
      reason: 'unreachable',
      delayMilliseconds: 2_000,
      nextAttemptAt: Date.now() + 2_000,
      cooldownUntil: Date.now() + 1_000,
    })
    expect(observedStages).toEqual(['joining'])
    expect(observedSurface).toEqual(['active'])

    firstJoinGate!.reject(new Error('sender offline'))
    await waitForController(controller, s => s.phase === 'failed' && s.error !== null)
    expect(controller.getSnapshot().connection).toEqual({ kind: 'idle' })
    expect(controller.presentation.viewStage.getSnapshot()).toBe('join-failed')
    expect(observedStages).toEqual(['joining', 'join-failed'])
    expect(observedSurface).toEqual(['active'])

    controller.dismissJoinFailure()
    expect(controller.presentation.viewStage.getSnapshot()).toBe('idle')
    expect(controller.presentation.surface.getSnapshot()).toBe('enter-another')
    expect(observedStages).toEqual(['joining', 'join-failed', 'idle'])
    expect(observedSurface).toEqual(['active', 'enter-another'])

    controller.openLocation({ capabilityInput: linkA, pageUrl: PAGE_URL })
    expect(controller.presentation.viewStage.getSnapshot()).toBe('joining')
    expect(controller.presentation.surface.getSnapshot()).toBe('active')
    await waitForController(controller, s => s.phase === 'browsing' && s.share !== null)
    expect(controller.presentation.viewStage.getSnapshot()).toBe('workspace')
    expect(observedSurface).toEqual(['active', 'enter-another', 'active'])
    const notificationsBeforeActivity = observedStages.length

    // High-frequency pathActivity updates and selection edits must not notify viewStage subscribers.
    emitPathActivity?.({ lanes: [{ laneId: 1, laneEpoch: 1, route: 'direct', recentContent: true }] })
    emitPathActivity?.({ lanes: [{ laneId: 1, laneEpoch: 1, route: 'direct', recentContent: false }] })
    controller.toggleSelection(baseShare.folderEntry.idText)
    expect(observedStages).toHaveLength(notificationsBeforeActivity)
    expect(observedSurface).toEqual(['active', 'enter-another', 'active'])

    // Replacement join transitions workspace -> joining -> workspace on failure rollback.
    controller.openLocation({ capabilityInput: linkB, pageUrl: PAGE_URL })
    await waitForController(controller, s => s.phase === 'browsing' && s.error !== null)
    expect(observedStages.slice(notificationsBeforeActivity)).toEqual(['joining', 'workspace'])
    expect(observedSurface).toEqual(['active', 'enter-another', 'active'])

    unsubscribeStage()
    unsubscribeSurface()
    await controller.dispose()
  })
})
