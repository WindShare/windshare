import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { DirectoryFailureError } from '../../src/catalog/client'
import { CatalogPageStoreError } from '../../src/catalog/page-store'
import { SelectionPolicy } from '../../src/catalog/selection'
import type { CatalogEntry } from '../../src/catalog/records'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { createReceivedProtocolError } from '../../src/session/diagnostics'
import { createDiagnosticIdentity } from '../../src/session/identities'
import type { FailureReportEvent } from '../../src/application/diagnostics/receive-trace'
import { RemoteOperationError } from '../../src/content/session-operations'
import { BrowserNavigationCoordinator } from '../../src/ui/controller/navigation'
import { captureLocation, ReceiverController } from '../../src/ui/controller'
import type {
  BrowseDirectory,
  BrowsePage,
  BrowserReceiverGateway,
  JoinedBrowserShare,
} from '../../src/application/browser-share/gateway'
import type { ReceiverSnapshot } from '../../src/ui/model'

const firstChild = directoryEntry(2, 'first', 'First')
const secondChild = directoryEntry(3, 'second', 'Second')

class NavigableJoinedShare {
  readonly descriptor = {
    shareInstance: identity(7),
    shareInstanceId: identityText(7),
    syntheticRoot: identity(1),
    syntheticRootId: identityText(1),
  }
  readonly recoveryIdentity = 'navigation-share'
  readonly protocolSessionId = identityText(8)
  selection = new SelectionPolicy(true)
  replaceSelection(selection: SelectionPolicy): void { this.selection = selection }
  readonly requests: Array<{
    readonly directory: BrowseDirectory
    readonly signal: AbortSignal | undefined
    readonly result: Deferred<BrowsePage>
  }> = []

  rootDirectory(): BrowseDirectory {
    return directory(1, 'root', [], ['root'])
  }

  childDirectory(parent: BrowseDirectory, entry: CatalogEntry): BrowseDirectory {
    if (entry.kind !== 'directory') throw new TypeError('not a directory')
    return directory(
      entry.id[0] ?? 0,
      entry.idText,
      [...parent.path, entry.name],
      [...parent.ancestry, entry.idText],
    )
  }

  async page(
    directory: BrowseDirectory,
    _pageIndex: number,
    options: { readonly signal?: AbortSignal } = {},
  ): Promise<BrowsePage> {
    if (directory.idText === 'root') {
      return browsePage(directory, [firstChild, secondChild])
    }
    const result = deferred<BrowsePage>()
    this.requests.push({ directory, signal: options.signal, result })
    // The fake deliberately ignores AbortSignal so tests exercise the stale
    // completion fence rather than relying on cooperative I/O cancellation.
    return result.promise
  }

  async prefetchPage(): Promise<void> {}

  subscribeCatalogScanProgress(): () => void {
    return () => undefined
  }

  get protocolSessionIdentity(): string {
    return this.protocolSessionId
  }

  subscribeConnection(listener: (snapshot: { kind: 'connected' }) => void): () => void {
    listener({ kind: 'connected' })
    return () => undefined
  }

  subscribePathActivity(): () => void { return () => undefined }

  subscribeProtocolGeneration(): () => void {
    return () => undefined
  }

  inspectSelection() {
    return Promise.resolve(Object.freeze({ kind: 'empty' as const }))
  }

  async close(): Promise<void> {}
}

beforeEach(() => {
  vi.stubGlobal('window', { navigator: { storage: {} } })
})

afterEach(() => vi.unstubAllGlobals())

describe('v2 receiver child navigation publication', () => {
  it('deduplicates a repeated pending click and publishes its breadcrumb only with the page', async () => {
    const { controller, joined } = await readyController()

    controller.openDirectory(firstChild.idText)
    controller.openDirectory(firstChild.idText)
    expect(joined.requests).toHaveLength(1)
    expect(controller.getSnapshot().breadcrumbs.map((item) => item.name)).toEqual([null])
    expect(controller.getSnapshot().rows.map((item) => item.id)).toEqual(['first', 'second'])

    const request = joined.requests[0]
    request?.result.resolve(browsePage(request.directory, [fileEntry(4, 'inside', 'inside.txt')]))
    await turns()
    expect(controller.getSnapshot().breadcrumbs.map((item) => item.name)).toEqual([
      null,
      'First',
    ])
    expect(controller.getSnapshot().rows.map((item) => item.id)).toEqual(['inside'])
    await controller.dispose()
  })

  it('keeps the committed route after failure and ignores a cancelled late success', async () => {
    const { controller, joined } = await readyController()

    controller.openDirectory(firstChild.idText)
    const failed = joined.requests[0]
    failed?.result.reject(new Error('listing failed'))
    await turns()
    expect(controller.getSnapshot()).toMatchObject({
      phase: 'browsing',
      error: null,
      browse: { kind: 'failed', error: 'listing failed' },
    })
    expect(controller.getSnapshot().breadcrumbs.map((item) => item.name)).toEqual([null])
    expect(controller.getSnapshot().rows.map((item) => item.id)).toEqual(['first', 'second'])

    controller.openDirectory(firstChild.idText)
    const stale = joined.requests[1]
    controller.openDirectory(secondChild.idText)
    const current = joined.requests[2]
    expect(stale?.signal?.aborted).toBe(true)
    current?.result.resolve(browsePage(current.directory, [fileEntry(5, 'current', 'current.txt')]))
    await turns()
    stale?.result.resolve(browsePage(stale.directory, [fileEntry(6, 'stale', 'stale.txt')]))
    await turns()

    expect(controller.getSnapshot().breadcrumbs.map((item) => item.name)).toEqual([
      null,
      'Second',
    ])
    expect(controller.getSnapshot().rows.map((item) => item.id)).toEqual(['current'])
    await controller.dispose()
  })
})

describe('browser navigation failure reporting', () => {
  it('reports a visible browse failure before publishing UI error state', async () => {
    const joined = new NavigableJoinedShare()
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const publicationOrder: string[] = []
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => {
        snapshot = next
        if (next.browse.error !== null) publicationOrder.push('visible-failure')
      },
      publicError: (error) => error instanceof Error ? error.message : 'failed',
      recordFailure: (event) => {
        reported.push(event)
        publicationOrder.push('failure-report')
      },
    })

    const root = joined.rootDirectory()
    await navigation.loadPage(root, 0, Object.freeze([root]))
    navigation.openDirectory(firstChild.idText)
    joined.requests[0]?.result.reject(new Error('listing failed'))
    await turns()

    expect(reported).toMatchObject([{ stage: 'browse', retryable: false }])
    expect(publicationOrder.slice(-2)).toEqual(['failure-report', 'visible-failure'])
  })

  it('keeps the browse result unchanged when diagnostic reporting throws', async () => {
    const joined = new NavigableJoinedShare()
    let snapshot = directNavigationSnapshot()
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => { snapshot = next },
      publicError: (error) => error instanceof Error ? error.message : 'failed',
      recordFailure: () => { throw new Error('diagnostic submit failed') },
    })
    const requested = directory(2, 'first', ['First'], ['first'])

    const loading = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[0]?.result.reject(new Error('listing failed'))
    await loading

    expect(snapshot.browse.error).toBe('listing failed')
  })

  it('does not report failures for replaced, successful, or cancelled page requests', async () => {
    const joined = new NavigableJoinedShare()
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => { snapshot = next },
      publicError: () => 'failed',
      recordFailure: (event) => reported.push(event),
    })
    const first = directory(2, 'first', ['First'], ['first'])
    const second = directory(3, 'second', ['Second'], ['second'])

    const stale = navigation.loadPage(first, 0, Object.freeze([first]))
    const current = navigation.loadPage(second, 0, Object.freeze([second]))
    joined.requests[1]?.result.resolve(browsePage(second, []))
    await current
    joined.requests[0]?.result.reject(new Error('late failure after replacement'))
    await stale

    const cancelled = navigation.loadPage(first, 0, Object.freeze([first]))
    navigation.cancel(new DOMException('cancelled', 'AbortError'))
    joined.requests[2]?.result.reject(new Error('late failure after cancel'))
    await cancelled

    expect(reported).toEqual([])
  })

  it('preserves retryable authority for authenticated directory operation failures', async () => {
    const joined = new NavigableJoinedShare()
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => { snapshot = next },
      publicError: () => 'failed',
      recordFailure: (event) => reported.push(event),
    })
    const requested = directory(2, 'first', ['First'], ['first'])
    const failure = authenticatedRemoteOperationError()

    const loading = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[0]?.result.reject(failure)
    await loading

    expect(snapshot.directoryRetryable).toBe(true)
    expect(reported).toEqual([{ stage: 'browse', error: failure, retryable: true }])
  })

  it('disables directory retry for permanent share capacity failures', async () => {
    const joined = new NavigableJoinedShare()
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => { snapshot = next },
      publicError: () => 'failed',
      recordFailure: (event) => reported.push(event),
    })
    const requested = directory(2, 'first', ['First'], ['first'])
    const permanentBudgetFailure = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(2),
      directoryIdText: 'first',
      attemptId: identity(3),
      attemptIdText: identityText(3),
      code: 0x2005,
      kind: 'resource-limit',
      retryable: false,
    }))

    const loading = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[0]?.result.reject(permanentBudgetFailure)
    await loading

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: { kind: 'shareCatalogLimit', detail: 'failed' },
    })
    expect(reported).toEqual([{ stage: 'browse', error: permanentBudgetFailure, retryable: false }])

    navigation.retryDirectory()
    expect(joined.requests).toHaveLength(1)

    const permanentOperationFailure = new RemoteOperationError(createReceivedProtocolError({
      requestKind: 'list_children', correlation: Object.freeze({
        protocolSessionId: createDiagnosticIdentity('protocol_session', identity(9)),
        protocolOperationId: createDiagnosticIdentity('protocol_operation', 11n),
      }), content: {
        scope: 'directory', code: 0x2005, retryable: false,
      },
    }))
    const secondLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[1]?.result.reject(permanentOperationFailure)
    await secondLoad

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: { kind: 'shareCatalogLimit', detail: 'failed' },
    })
    navigation.retryDirectory()
    expect(joined.requests).toHaveLength(2)

    const browserCacheLimit = new CatalogPageStoreError('resource-limit', 'cache full')
    const thirdLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[2]?.result.reject(browserCacheLimit)
    await thirdLoad

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: { kind: 'browserCatalogLimit', detail: 'failed' },
    })
    navigation.retryDirectory()
    expect(joined.requests).toHaveLength(3)

    const transientBudgetFailure = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(2),
      directoryIdText: 'first',
      attemptId: identity(4),
      attemptIdText: identityText(4),
      code: 0x2005,
      kind: 'resource-limit',
      retryable: true,
      retryAfterMilliseconds: 250,
    }))
    const fourthLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[3]?.result.reject(transientBudgetFailure)
    await fourthLoad

    expect(snapshot.directoryRetryable).toBe(true)
    expect(snapshot.browse).toEqual({ kind: 'failed', error: 'failed' })
  })
})

describe('v2 receiver capability lifecycle', () => {
  it('erases the location before publishing the location-cleared milestone', () => {
    const completeUrl = 'https://receiver.invalid/s/share#actual-location-key'
    const events: string[] = []
    const history = {
      state: { route: 'receiver' },
      replaceState: (_state: unknown, _unused: string, url: URL | string | null | undefined) => {
        events.push('history-replaced')
        expect(new URL(String(url)).hash).toBe('')
      },
    }
    const windowPort = {
      location: { href: completeUrl },
      history,
    } as unknown as Window

    const captured = captureLocation(windowPort, {
      onSecurityMilestone: (milestone) => events.push(milestone),
    })

    expect(events).toEqual(['history-replaced', 'location-cleared'])
    expect(captured).toEqual({
      capabilityInput: completeUrl,
      pageUrl: 'https://receiver.invalid/s/share',
      diagnosticsRequested: false,
    })
    expect(Object.isFrozen(captured)).toBe(true)
  })

  it('publishes key clearing synchronously and redacts nested gateway failures before UI state', async () => {
    const key = 'actual-separate-key-for-this-invocation'
    const milestones: string[] = []
    const gatewayInputs: string[] = []
    const gateway = {
      join: async (input: string) => {
        gatewayInputs.push(input)
        throw new AggregateError(
          [new Error(`nested capability ${input}`)],
          `gateway rejected ${input}`,
        )
      },
    } as unknown as BrowserReceiverGateway
    const controller = new ReceiverController(gateway, {
      onSecurityMilestone: (milestone) => milestones.push(milestone),
    })
    controller.initialize({ capabilityInput: null, pageUrl: 'https://receiver.invalid/s/share' })

    controller.submitKey(key)
    expect(milestones).toEqual(['key-cleared'])
    expect(gatewayInputs).toEqual([])
    await turns()

    const failure = controller.getSnapshot()
    expect(gatewayInputs).toEqual([key])
    expect(failure.phase).toBe('failed')
    expect(failure.error).toEqual({
      kind: 'open',
      detail: expect.stringContaining('[separate-key redacted]'),
    })
    expect(JSON.stringify(failure.error)).not.toContain(key)
    await controller.dispose()
  })

  it('prefetches the next page after rendering, adopts matching prefetch on flip, skips loading flash on cache hits, and aborts prefetch when leaving', async () => {
    const root = directory(1, 'root', [], ['root'])
    const other = directory(2, 'other', ['Other'], ['root', 'other'])
    const prefetches: Array<{
      readonly directoryId: string
      readonly pageIndex: number
      readonly signal: AbortSignal | undefined
      readonly gate: Deferred<void>
    }> = []
    const page1Gate = deferred<BrowsePage>()
    const cached = new Map<string, BrowsePage>()

    const makePage = (dir: BrowseDirectory, pageIndex: number): BrowsePage => Object.freeze({
      directory: dir,
      pageIndex,
      pageCount: dir.idText === 'root' ? 3 : 1,
      omittedCount: dir.idText === 'root' ? 2n : 0n,
      entries: Object.freeze([fileEntry(10 + pageIndex, `f-${pageIndex}`, `file-${pageIndex}.txt`)]),
    })

    const joined = {
      recoveryIdentity: 'prefetch-share',
      selection: new SelectionPolicy(true),
      peekCachedPage: (dir: BrowseDirectory, pageIndex: number): BrowsePage | undefined =>
        cached.get(`${dir.idText}#${pageIndex}`),
      page: async (dir: BrowseDirectory, pageIndex: number): Promise<BrowsePage> => {
        if (dir.idText === 'root' && pageIndex === 1) {
          return page1Gate.promise
        }
        const page = makePage(dir, pageIndex)
        cached.set(`${dir.idText}#${pageIndex}`, page)
        return page
      },
      prefetchPage: (dir: BrowseDirectory, pageIndex: number, signal?: AbortSignal): Promise<void> => {
        const gate = deferred<void>()
        prefetches.push({ directoryId: dir.idText, pageIndex, signal, gate })
        return gate.promise
      },
    } as unknown as JoinedBrowserShare

    let snapshot = directNavigationSnapshot()
    const publishedBrowseKinds: string[] = []
    const coordinator = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: next => {
        snapshot = next
        publishedBrowseKinds.push(next.browse.kind)
      },
      publicError: String,
    })

    // Page 0 renders immediately with exact omittedCount and starts prefetching page 1.
    await coordinator.loadPage(root, 0, [root])
    expect(snapshot.pageIndex).toBe(0)
    expect(snapshot.pageCount).toBe(3)
    expect(snapshot.omittedCount).toBe(2n)
    expect(prefetches).toHaveLength(1)
    expect(prefetches[0]).toMatchObject({ directoryId: 'root', pageIndex: 1 })
    expect(prefetches[0]!.signal?.aborted).toBe(false)

    // Navigating to page 1 adopts the matching in-flight prefetch without aborting it.
    const navPage1 = coordinator.loadPage(root, 1, [root])
    expect(prefetches[0]!.signal?.aborted).toBe(false)

    page1Gate.resolve(makePage(root, 1))
    prefetches[0]!.gate.resolve()
    await navPage1

    // Page 1 publishes and schedules prefetch for page 2.
    expect(snapshot.pageIndex).toBe(1)
    expect(prefetches).toHaveLength(2)
    expect(prefetches[1]).toMatchObject({ directoryId: 'root', pageIndex: 2 })
    expect(prefetches[1]!.signal?.aborted).toBe(false)

    // Flipping back to cached page 0 skips the loading notice flicker.
    publishedBrowseKinds.length = 0
    await coordinator.loadPage(root, 0, [root])
    expect(snapshot.pageIndex).toBe(0)
    expect(publishedBrowseKinds).toEqual(['ready'])

    // Navigating to a different directory cancels the pending page 1 prefetch immediately.
    await coordinator.loadPage(other, 0, [root, other])
    expect(prefetches.at(-1)!.signal?.aborted).toBe(true)
    expect(snapshot.omittedCount).toBe(0n)
    coordinator.cancel(new DOMException('Done', 'AbortError'))
  })
})

async function readyController(): Promise<{
  readonly controller: ReceiverController
  readonly joined: NavigableJoinedShare
}> {
  const joined = new NavigableJoinedShare()
  const gateway = {
    join: async () => joined as unknown as JoinedBrowserShare,
  } as unknown as BrowserReceiverGateway
  const controller = new ReceiverController(gateway)
  controller.initialize({ capabilityInput: 'key', pageUrl: 'https://receiver.invalid/s/share' })
  await vi.waitFor(() => expect(controller.getSnapshot().phase).toBe('browsing'))
  return { controller, joined }
}

function browsePage(
  browseDirectory: BrowseDirectory,
  entries: readonly CatalogEntry[],
): BrowsePage {
  return Object.freeze({
    directory: browseDirectory,
    pageIndex: 0,
    pageCount: 1,
    omittedCount: 0n,
    entries: Object.freeze([...entries]),
  })
}

function directoryEntry(first: number, idText: string, name: string): CatalogEntry {
  return Object.freeze({ kind: 'directory', id: identity(first), idText, name })
}

function fileEntry(first: number, idText: string, name: string): CatalogEntry {
  return Object.freeze({ kind: 'file', id: identity(first), idText, name, expectedSize: 1n })
}

function directory(
  first: number,
  idText: string,
  path: readonly string[],
  ancestry: readonly string[],
): BrowseDirectory {
  return Object.freeze({
    id: identity(first),
    idText,
    path: Object.freeze([...path]),
    ancestry: Object.freeze([...ancestry]),
  })
}

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

function identityText(first: number): string {
  return encodeBase64Url(identity(first))
}

function directNavigationSnapshot(): ReceiverSnapshot {
  return {
    phase: 'browsing',
    status: 'ready',
    error: null,
    rows: Object.freeze([]),
    breadcrumbs: Object.freeze([]),
    pageIndex: 0,
    pageCount: 1,
    omittedCount: 0n,
    selectedVisibleFiles: 0,
    selectedVisibleBytes: 0n,
    directoryRetryable: false,
  } as unknown as ReceiverSnapshot
}

function authenticatedRemoteOperationError(): RemoteOperationError {
  return new RemoteOperationError(createReceivedProtocolError({
    requestKind: 'list_children', correlation: Object.freeze({
      protocolSessionId: createDiagnosticIdentity('protocol_session', identity(9)),
      protocolOperationId: createDiagnosticIdentity('protocol_operation', 10n),
    }), content: {
      scope: 'directory', code: 0x21, retryable: true, retryAfterMilliseconds: 250
    }
  }))
}

interface Deferred<T> {
  readonly promise: Promise<T>
  resolve(value: T): void
  reject(error: unknown): void
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((complete, fail) => {
    resolve = complete
    reject = fail
  })
  return { promise, resolve, reject }
}

async function turns(): Promise<void> {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}
