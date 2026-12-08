import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { CatalogClient, DirectoryFailureError } from '../../src/catalog/client'
import { CatalogPageStoreError } from '../../src/catalog/page-store'
import { SelectionPolicy } from '../../src/catalog/selection'
import {
  DIRECTORY_FAILURE_CODE_PERMISSION,
  DIRECTORY_FAILURE_CODE_STALE,
  type CatalogEntry,
} from '../../src/catalog/records'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { createReceivedProtocolError } from '../../src/session/diagnostics'
import { createDiagnosticIdentity } from '../../src/session/identities'
import type { FailureReportEvent } from '../../src/application/diagnostics/receive-trace'
import { RemoteOperationError } from '../../src/content/session-operations'
import { BrowserNavigationCoordinator } from '../../src/ui/controller/navigation'
import { captureLocation, ReceiverController } from '../../src/ui/controller'
import {
  JoinedBrowserShare,
  type BrowseDirectory,
  type BrowsePage,
  type BrowseSession,
  type BrowserReceiverGateway,
} from '../../src/application/browser-share/gateway'
import type { ReceiverSnapshot } from '../../src/ui/model'
import {
  createSignedCatalogFixture,
  signedCatalogIdentity,
  type SealedCatalogPage,
  type SignedCatalogFixture,
} from '../catalog/signed-catalog-fixture'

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

  createBrowseSession(): BrowseSession {
    return {
      page: (directory, pageIndex, options) => this.page(directory, pageIndex, options),
      peekCachedPage: () => undefined,
      cancel: () => undefined,
    }
  }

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

  it('maps permanent stale directory failures to non-retryable source-changed', async () => {
    const joined = new NavigableJoinedShare()
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const navigation = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined as unknown as JoinedBrowserShare,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: (next) => { snapshot = next },
      publicError: () => 'Directory scan failed with authenticated code 0x2001',
      recordFailure: (event) => reported.push(event),
    })
    const requested = directory(2, 'first', ['First'], ['first'])
    const staleFailure = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(2),
      directoryIdText: 'first',
      attemptId: identity(5),
      attemptIdText: identityText(5),
      code: DIRECTORY_FAILURE_CODE_STALE,
      kind: 'stale',
      retryable: false,
    }))

    const firstLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[0]?.result.reject(staleFailure)
    await firstLoad

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: { kind: 'source-changed', scope: 'directory' },
    })
    expect(reported).toEqual([{ stage: 'browse', error: staleFailure, retryable: false }])

    navigation.retryDirectory()
    expect(joined.requests).toHaveLength(1)

    const staleOperation = new RemoteOperationError(createReceivedProtocolError({
      requestKind: 'list_children',
      correlation: Object.freeze({
        protocolSessionId: createDiagnosticIdentity('protocol_session', identity(9)),
        protocolOperationId: createDiagnosticIdentity('protocol_operation', 12n),
      }),
      content: { scope: 'directory', code: DIRECTORY_FAILURE_CODE_STALE, retryable: false },
    }))
    const secondLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[1]?.result.reject(staleOperation)
    await secondLoad

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: { kind: 'source-changed', scope: 'directory' },
    })

    const retryableStale = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(2),
      directoryIdText: 'first',
      attemptId: identity(6),
      attemptIdText: identityText(6),
      code: DIRECTORY_FAILURE_CODE_STALE,
      kind: 'stale',
      retryable: true,
      retryAfterMilliseconds: 250,
    }))
    const thirdLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[2]?.result.reject(retryableStale)
    await thirdLoad

    expect(snapshot.directoryRetryable).toBe(true)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: 'Directory scan failed with authenticated code 0x2001',
    })

    const permissionFailure = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(2),
      directoryIdText: 'first',
      attemptId: identity(7),
      attemptIdText: identityText(7),
      code: DIRECTORY_FAILURE_CODE_PERMISSION,
      kind: 'permission',
      retryable: false,
    }))
    const fourthLoad = navigation.loadPage(requested, 0, Object.freeze([requested]))
    joined.requests[3]?.result.reject(permissionFailure)
    await fourthLoad

    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.browse).toEqual({
      kind: 'failed',
      error: 'Directory scan failed with authenticated code 0x2001',
    })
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

  it('owns a per-share BrowseSession, skips loading flash on cache hits, and cancels the session on cancel or share replacement', async () => {
    const root = directory(1, 'root', [], ['root'])
    const other = directory(2, 'other', ['Other'], ['root', 'other'])
    const pageCalls: Array<{
      readonly share: string
      readonly directoryId: string
      readonly pageIndex: number
      readonly explicitRetry: boolean | undefined
    }> = []
    const cancelReasons: Array<{ readonly share: string; readonly reason: unknown }> = []
    let sessionCreations = 0

    const makePage = (dir: BrowseDirectory, pageIndex: number): BrowsePage => Object.freeze({
      directory: dir,
      pageIndex,
      pageCount: dir.idText === 'root' ? 3 : 1,
      omittedCount: dir.idText === 'root' ? 2n : 0n,
      entries: Object.freeze([fileEntry(10 + pageIndex, `f-${pageIndex}`, `file-${pageIndex}.txt`)]),
    })

    const makeShare = (shareName: string): JoinedBrowserShare => {
      const cached = new Map<string, BrowsePage>()
      return {
        recoveryIdentity: shareName,
        selection: new SelectionPolicy(true),
        createBrowseSession: (): BrowseSession => {
          sessionCreations += 1
          return {
            peekCachedPage: (dir: BrowseDirectory, pageIndex: number): BrowsePage | undefined =>
              cached.get(`${dir.idText}#${pageIndex}`),
            page: async (
              dir: BrowseDirectory,
              pageIndex: number,
              options: { readonly signal?: AbortSignal; readonly explicitRetry?: boolean } = {},
            ): Promise<BrowsePage> => {
              pageCalls.push({
                share: shareName,
                directoryId: dir.idText,
                pageIndex,
                explicitRetry: options.explicitRetry,
              })
              const page = makePage(dir, pageIndex)
              cached.set(`${dir.idText}#${pageIndex}`, page)
              return page
            },
            cancel: (reason: unknown): void => {
              cancelReasons.push({ share: shareName, reason })
            },
          }
        },
      } as unknown as JoinedBrowserShare
    }

    let activeJoined = makeShare('share-a')
    let snapshot = directNavigationSnapshot()
    const publishedBrowseKinds: string[] = []
    const coordinator = new BrowserNavigationCoordinator({
      currentJoinedShare: () => activeJoined,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: next => {
        snapshot = next
        publishedBrowseKinds.push(next.browse.kind)
      },
      publicError: String,
    })

    // Page 0 renders through the owned BrowseSession and reuses it across navigations on the same share.
    await coordinator.loadPage(root, 0, [root])
    expect(sessionCreations).toBe(1)
    expect(snapshot.pageIndex).toBe(0)
    expect(snapshot.pageCount).toBe(3)
    expect(snapshot.omittedCount).toBe(2n)
    expect(pageCalls).toEqual([
      { share: 'share-a', directoryId: 'root', pageIndex: 0, explicitRetry: false },
    ])

    // Flipping back to cached page 0 skips the loading notice flicker without recreating the session.
    publishedBrowseKinds.length = 0
    await coordinator.loadPage(root, 0, [root])
    expect(sessionCreations).toBe(1)
    expect(snapshot.pageIndex).toBe(0)
    expect(publishedBrowseKinds).toEqual(['ready'])

    // Navigating to another directory reuses the same session and updates omittedCount.
    await coordinator.loadPage(other, 0, [root, other])
    expect(sessionCreations).toBe(1)
    expect(snapshot.omittedCount).toBe(0n)
    expect(pageCalls.at(-1)).toEqual({
      share: 'share-a',
      directoryId: 'other',
      pageIndex: 0,
      explicitRetry: false,
    })

    // Switching to another share automatically cancels share-a's BrowseSession and opens one for share-b.
    activeJoined = makeShare('share-b')
    await coordinator.loadPage(root, 0, [root])
    expect(sessionCreations).toBe(2)
    expect(cancelReasons).toHaveLength(1)
    expect(cancelReasons[0]?.share).toBe('share-a')

    // Explicit navigation cancellation cancels share-b's active BrowseSession with the caller's reason.
    const cancelReason = new DOMException('Done', 'AbortError')
    coordinator.cancel(cancelReason)
    expect(cancelReasons).toHaveLength(2)
    expect(cancelReasons[1]).toEqual({ share: 'share-b', reason: cancelReason })
  })

  it('skips the redundant loading flash when retryDirectory hits a page that is already cached', async () => {
    const root = directory(1, 'root', [], ['root'])
    const cached = new Map<string, BrowsePage>()
    const retryableFailure = new DirectoryFailureError(Object.freeze({
      shareInstance: identity(7),
      directoryId: identity(1),
      directoryIdText: 'root',
      attemptId: identity(3),
      attemptIdText: identityText(3),
      code: 0x2007,
      kind: 'retryable',
      retryable: true,
      retryAfterMilliseconds: 250,
    }))
    const readyPage: BrowsePage = Object.freeze({
      directory: root,
      pageIndex: 0,
      pageCount: 1,
      omittedCount: 0n,
      entries: Object.freeze([fileEntry(10, 'f-0', 'file-0.txt')]),
    })
    let failNext = true
    const joined = {
      recoveryIdentity: 'share-retry-cache',
      selection: new SelectionPolicy(true),
      createBrowseSession: (): BrowseSession => ({
        peekCachedPage: (dir, pageIndex) => cached.get(`${dir.idText}#${pageIndex}`),
        page: async (dir, pageIndex) => {
          if (failNext) throw retryableFailure
          const hit = cached.get(`${dir.idText}#${pageIndex}`) ?? readyPage
          cached.set(`${dir.idText}#${pageIndex}`, hit)
          return hit
        },
        cancel: () => undefined,
      }),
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
      publicError: () => 'retryable failure',
    })

    // Initial uncached attempt fails and arms retryDirectory.
    await coordinator.loadPage(root, 0, [root])
    expect(publishedBrowseKinds).toEqual(['loading', 'failed'])
    expect(snapshot.directoryRetryable).toBe(true)

    // Simulate a background load/lookup populating the page cache before the user clicks Retry.
    failNext = false
    cached.set('root#0', readyPage)
    publishedBrowseKinds.length = 0

    coordinator.retryDirectory()
    await vi.waitFor(() => expect(snapshot.browse.kind).toBe('ready'))

    expect(publishedBrowseKinds).toEqual(['ready'])
    expect(snapshot.directoryRetryable).toBe(false)
    expect(snapshot.rows.map(row => row.name)).toEqual(['file-0.txt'])
  })

  it('handles retry-to-pagination and evicted-previous-to-next switches cleanly over a real BrowseSession', async () => {
    const fixture = createSignedCatalogFixture()
    const rootId = fixture.descriptor.syntheticRoot
    const pages = await sealSignedPages(fixture, rootId, signedCatalogIdentity(0x55), 3)

    let page1Calls = 0
    let page0Calls = 0
    let page0Aborted = 0
    const retryPage1Started = deferred<void>()
    const releaseRetryPage1 = deferred<void>()
    const rewindPage0Started = deferred<void>()
    const releaseRewindPage0 = deferred<void>()
    const prefetchPage2Started = deferred<void>()
    let blockPage2Prefetch = true

    const catalog = new CatalogClient({
      descriptor: fixture.descriptor,
      // Hold ~1 page (~1.7 KiB) so advancing to page 1 evicts page 0 while parking cursor@2.
      browseCacheLimits: { maxBytes: 2 * 1024, maxCursors: 2 },
      operations: {
        fetchPage: async (request, signal) => {
          if (request.pageIndex === 0) {
            page0Calls += 1
            if (page0Calls > 1) {
              signal.addEventListener('abort', () => { page0Aborted += 1 }, { once: true })
              rewindPage0Started.resolve()
              await releaseRewindPage0.promise
              signal.throwIfAborted()
            }
          } else if (request.pageIndex === 1) {
            page1Calls += 1
            if (page1Calls === 1) {
              throw authenticatedRemoteOperationError()
            }
            if (page1Calls === 2) {
              retryPage1Started.resolve()
              await releaseRetryPage1.promise
              signal.throwIfAborted()
            }
          } else if (request.pageIndex === 2 && blockPage2Prefetch) {
            const aborted = deferred<void>()
            signal.addEventListener('abort', () => aborted.resolve(), { once: true })
            prefetchPage2Started.resolve()
            await aborted.promise
            signal.throwIfAborted()
          }
          return pages[request.pageIndex]!.object
        },
      },
    })

    const joined = new JoinedBrowserShare({
      descriptor: fixture.descriptor,
      supervisor: { close: async () => undefined } as never,
      catalog,
      recoveryIdentity: 'real-browse-session-handoff',
    })
    const reported: FailureReportEvent[] = []
    let snapshot = directNavigationSnapshot()
    const coordinator = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: next => { snapshot = next },
      publicError: error => error instanceof Error ? error.message : 'failed',
      recordFailure: event => reported.push(event),
    })

    try {
      const root = joined.rootDirectory()
      await coordinator.loadPage(root, 0, [root])
      // Wait for page 1's background prefetch attempt (which fails silently when not adopted),
      // then trigger a foreground page 1 navigation that fails retryably.
      await vi.waitFor(() => expect(page1Calls).toBe(1))
      await turns()
      // Reset counter so foreground showPage(1) hits the retryable error and arms retryDirectory.
      page1Calls = 0
      coordinator.showPage(1)
      await vi.waitFor(() => expect(snapshot.browse.kind).toBe('failed'))
      expect(snapshot.directoryRetryable).toBe(true)
      expect(reported).toHaveLength(1)

      // Scenario 1: Click Retry on page 1, then click Next (showPage(1)) while retry is in-flight.
      // The in-flight retry must stay alive and resolve cleanly with no AbortError failure.
      coordinator.retryDirectory()
      await retryPage1Started.promise
      coordinator.showPage(1)
      releaseRetryPage1.resolve()
      await vi.waitFor(() => expect(snapshot.browse).toEqual({ kind: 'ready', error: null }))
      expect(snapshot.pageIndex).toBe(1)
      expect(snapshot.directoryRetryable).toBe(false)
      expect(page1Calls).toBe(2)
      expect(reported).toHaveLength(1)
      await prefetchPage2Started.promise

      // Scenario 2: On page 1 (page 0 evicted, cursor parked at 2), click Previous (page 0)
      // and while page 0 is still loading click Next (page 2). Page 0 aborts cleanly and
      // page 2 resolves directly via cursor@2 without inheriting AbortError.
      blockPage2Prefetch = false
      coordinator.showPage(0)
      await rewindPage0Started.promise
      coordinator.showPage(2)

      await vi.waitFor(() => expect(snapshot.browse).toEqual({ kind: 'ready', error: null }))
      expect(snapshot.pageIndex).toBe(2)
      expect(page0Aborted).toBe(1)
      expect(reported).toHaveLength(1)
      releaseRewindPage0.resolve()
    } finally {
      coordinator.cancel(new DOMException('Done', 'AbortError'))
      await joined.close()
      fixture.close()
    }
  })
})

describe('browser navigation page guards and cleanup', () => {
  it('ignores NaN and non-integer indices in showPage and rejects them before aborting in loadPage', async () => {
    const root = directory(1, 'root', [], ['root'])
    const page0: BrowsePage = Object.freeze({
      directory: root,
      pageIndex: 0,
      pageCount: 3,
      omittedCount: 0n,
      entries: Object.freeze([fileEntry(10, 'f-0', 'file-0.txt')]),
    })
    const page1: BrowsePage = Object.freeze({
      directory: root,
      pageIndex: 1,
      pageCount: 3,
      omittedCount: 0n,
      entries: Object.freeze([fileEntry(11, 'f-1', 'file-1.txt')]),
    })
    const pendingPage1 = deferred<BrowsePage>()
    let page1Signal: AbortSignal | undefined
    const peekCalls: number[] = []
    const pageCalls: number[] = []

    const joined = {
      recoveryIdentity: 'share-page-index-guards',
      selection: new SelectionPolicy(true),
      createBrowseSession: (): BrowseSession => ({
        peekCachedPage: (_dir, pageIndex) => {
          peekCalls.push(pageIndex)
          return undefined
        },
        page: async (_dir, pageIndex, options = {}) => {
          pageCalls.push(pageIndex)
          if (pageIndex === 0) return page0
          page1Signal = options.signal
          return pendingPage1.promise
        },
        cancel: () => undefined,
      }),
    } as unknown as JoinedBrowserShare

    let snapshot = directNavigationSnapshot()
    const coordinator = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: next => { snapshot = next },
      publicError: String,
    })

    await coordinator.loadPage(root, 0, [root])
    const loadingPage1 = coordinator.loadPage(root, 1, [root])
    await vi.waitFor(() => expect(page1Signal).toBeDefined())
    peekCalls.length = 0
    pageCalls.length = 0

    for (const invalidIndex of [Number.NaN, 1.5, Number.POSITIVE_INFINITY, -1, 3]) {
      coordinator.showPage(invalidIndex)
    }
    expect(peekCalls).toEqual([])
    expect(pageCalls).toEqual([])
    expect(page1Signal?.aborted).toBe(false)

    for (const invalidIndex of [Number.NaN, 0.5, Number.POSITIVE_INFINITY, -1]) {
      await expect(coordinator.loadPage(root, invalidIndex, [root])).rejects.toThrow(RangeError)
    }
    expect(peekCalls).toEqual([])
    expect(pageCalls).toEqual([])
    expect(page1Signal?.aborted).toBe(false)

    pendingPage1.resolve(page1)
    await loadingPage1
    expect(snapshot.browse).toEqual({ kind: 'ready', error: null })
    expect(snapshot.pageIndex).toBe(1)
  })

  it('cleans up pending navigation and loading state when peekCachedPage throws synchronously', async () => {
    const root = directory(1, 'root', [], ['root'])
    const page1: BrowsePage = Object.freeze({
      directory: root,
      pageIndex: 1,
      pageCount: 2,
      omittedCount: 0n,
      entries: Object.freeze([fileEntry(11, 'f-1', 'file-1.txt')]),
    })
    let failPeek = true
    const reported: FailureReportEvent[] = []
    const joined = {
      recoveryIdentity: 'share-peek-throw',
      selection: new SelectionPolicy(true),
      createBrowseSession: (): BrowseSession => ({
        peekCachedPage: () => {
          if (failPeek) {
            throw new CatalogPageStoreError('local-storage', 'Catalog page store is closed')
          }
          return undefined
        },
        page: async () => page1,
        cancel: () => undefined,
      }),
    } as unknown as JoinedBrowserShare

    let snapshot = directNavigationSnapshot()
    const coordinator = new BrowserNavigationCoordinator({
      currentJoinedShare: () => joined,
      isDisposed: () => false,
      snapshot: () => snapshot,
      publish: next => { snapshot = next },
      publicError: error => error instanceof Error ? error.message : 'failed',
      recordFailure: event => reported.push(event),
    })

    await coordinator.loadPage(root, 1, [root])
    expect(snapshot.browse.kind).toBe('failed')
    expect(snapshot.directoryRetryable).toBe(false)
    expect(reported).toHaveLength(1)

    // #loadingDirectory must be cleared so subsequent background scan progress
    // cannot flip the settled failed state back into loading.
    coordinator.catalogScanProgress(joined, {
      directoryId: root.id,
      attemptId: identity(2),
      discoveredEntries: 42n,
    })
    expect(snapshot.browse.kind).toBe('failed')

    // #pendingNavigation / #navigation must be cleared so retrying the same
    // target page is not suppressed as a duplicate in-flight navigation.
    failPeek = false
    await coordinator.loadPage(root, 1, [root])
    expect(snapshot.browse).toEqual({ kind: 'ready', error: null })
    expect(snapshot.pageIndex).toBe(1)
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

async function sealSignedPages(
  fixture: SignedCatalogFixture,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  pageCount: number,
): Promise<readonly SealedCatalogPage[]> {
  const pages: SealedCatalogPage[] = []
  let previousCommitment: Uint8Array<ArrayBuffer> = new Uint8Array(32)
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    const sealed = await fixture.sealPage({
      directoryId,
      generation,
      pageIndex,
      pageCount,
      previousCommitment,
      omittedCount: 0n,
      entries: [{
        kind: 'file',
        id: signedCatalogIdentity(0x60 + pageIndex),
        name: `page-${String(pageIndex).padStart(2, '0')}.bin`,
        expectedSize: BigInt((pageIndex + 1) * 64),
      }],
    })
    pages.push(sealed)
    previousCommitment = sealed.commitment
  }
  return pages
}

async function turns(): Promise<void> {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}
