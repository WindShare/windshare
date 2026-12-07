import { DirectoryFailureError, type CatalogScanProgress } from '../../catalog/client'
import type { CatalogEntry } from '../../catalog/records'
import { RemoteOperationError } from '../../content/session-operations'
import { equalBytes } from '../../crypto/bytes'
import type { FailureReporter } from '../../application/diagnostics/receive-trace'
import type {
  BrowseDirectory,
  BrowsePage,
  BrowseSession,
  JoinedBrowserShare,
} from '../../application/browser-share/gateway'
import { breadcrumbsFor, projectBrowsePage, type RetryableBrowseRequest } from '../controller-state'
import type { ReceiverSnapshot } from '../model'
import { mapReceiverFailure } from './failures'

export interface BrowserNavigationCoordinatorOptions {
  readonly currentJoinedShare: () => JoinedBrowserShare | undefined
  readonly isDisposed: () => boolean
  readonly snapshot: () => ReceiverSnapshot
  readonly publish: (snapshot: ReceiverSnapshot) => void
  readonly publicError: (error: unknown) => string
  readonly onPageCommitted?: (page: BrowsePage) => void
  readonly recordFailure?: FailureReporter
}

export class BrowserNavigationCoordinator {
  readonly #options: BrowserNavigationCoordinatorOptions
  #page: BrowsePage | undefined
  #directories: BrowseDirectory[] = []
  #entries = new Map<string, CatalogEntry>()
  #navigation: AbortController | undefined
  #browseSession: { readonly joined: JoinedBrowserShare; readonly session: BrowseSession } | undefined
  #pendingNavigation: { readonly targetKey: string; readonly explicitRetry: boolean } | undefined
  #loadingDirectory: BrowseDirectory | undefined
  #retryableBrowse: RetryableBrowseRequest | undefined

  constructor(options: BrowserNavigationCoordinatorOptions) {
    this.#options = options
  }

  get page(): BrowsePage | undefined {
    return this.#page
  }

  get entryCount(): number {
    return this.#entries.size
  }

  entry(id: string): CatalogEntry | undefined {
    return this.#entries.get(id)
  }

  cancel(reason: unknown): void {
    this.#navigation?.abort(reason)
    this.#navigation = undefined
    this.#cancelBrowseSession(reason)
    this.#pendingNavigation = undefined
    this.#loadingDirectory = undefined
    this.#retryableBrowse = undefined
  }

  clearCatalog(): void {
    this.#page = undefined
    this.#directories = []
    this.#entries.clear()
  }

  openDirectory(id: string): void {
    const joined = this.#options.currentJoinedShare()
    const page = this.#page
    const entry = this.#entries.get(id)
    if (joined === undefined || page === undefined || entry?.kind !== 'directory') return
    let child: BrowseDirectory
    try {
      child = joined.childDirectory(page.directory, entry)
    } catch (error) {
      this.#reportFailure(error, false)
      this.#options.publish({
        ...this.#options.snapshot(),
        browse: { kind: 'failed', error: mapReceiverFailure(error, this.#options.publicError) },
        directoryRetryable: false,
      })
      return
    }
    const route = Object.freeze([...this.#directories, child])
    this.loadPage(child, 0, route).catch(() => undefined)
  }

  openBreadcrumb(index: number): void {
    const directory = this.#directories[index]
    if (directory === undefined || index === this.#directories.length - 1) return
    const route = Object.freeze(this.#directories.slice(0, index + 1))
    this.loadPage(directory, 0, route).catch(() => undefined)
  }

  showPage(index: number): void {
    const directory = this.#page?.directory
    if (directory === undefined || !isValidPageIndex(index) || index >= this.#options.snapshot().pageCount) return
    this.loadPage(directory, index, this.#directories).catch(() => undefined)
  }

  retryDirectory(): void {
    const retry = this.#retryableBrowse
    if (retry !== undefined && this.#options.snapshot().directoryRetryable) {
      this.loadPage(retry.directory, retry.pageIndex, retry.route, true).catch(() => undefined)
    }
  }

  async loadPage(
    directory: BrowseDirectory,
    pageIndex: number,
    route: readonly BrowseDirectory[],
    explicitRetry = false,
  ): Promise<void> {
    const joined = this.#options.currentJoinedShare()
    if (joined === undefined) return
    const candidateRoute = Object.freeze([...route])
    if (candidateRoute.at(-1)?.idText !== directory.idText) {
      throw new TypeError('Browse route does not end at its requested directory')
    }
    if (!isValidPageIndex(pageIndex)) {
      throw new RangeError('Catalog page index must be a non-negative safe integer')
    }
    const targetKey = this.#targetKey(joined, candidateRoute, pageIndex)
    if (this.#isDuplicateNavigation(targetKey, explicitRetry)) return

    this.#navigation?.abort(new DOMException('A newer browse request replaced this one', 'AbortError'))
    const session = this.#sessionFor(joined)
    const navigation = new AbortController()
    this.#navigation = navigation
    this.#pendingNavigation = { targetKey, explicitRetry }
    this.#loadingDirectory = directory
    try {
      // Keep cache probing and loading publication inside try/finally so a
      // synchronous throw cannot strand pending navigation or loading-directory state.
      if (session.peekCachedPage(directory, pageIndex) === undefined) {
        this.#options.publish({
          ...this.#options.snapshot(),
          browse: { kind: 'loading', directoryName: directory.path.at(-1) ?? null, error: null },
          directoryRetryable: false,
        })
      }
      const page = await session.page(directory, pageIndex, {
        signal: navigation.signal,
        explicitRetry,
      })
      navigation.signal.throwIfAborted()
      if (!this.#canPublish(navigation, joined)) {
        if (
          this.#browseSession?.session === session &&
          (this.#options.currentJoinedShare() !== joined || this.#options.isDisposed())
        ) {
          this.#cancelBrowseSession(new DOMException('Browse navigation superseded', 'AbortError'))
        }
        return
      }
      // Route, page, rows, and breadcrumbs publish atomically so stale pages stay invisible.
      this.#directories = [...candidateRoute]
      this.#page = page
      this.#options.onPageCommitted?.(page)
      this.#retryableBrowse = undefined
      this.publishPage(page)
    } catch (error) {
      this.#settleNavigationFailure(navigation, directory, pageIndex, candidateRoute, error)
    } finally {
      if (this.#navigation === navigation) {
        this.#loadingDirectory = undefined
        this.#pendingNavigation = undefined
        this.#navigation = undefined
      }
    }
  }

  catalogScanProgress(joined: JoinedBrowserShare, progress: CatalogScanProgress): void {
    const directory = this.#loadingDirectory
    if (
      this.#options.currentJoinedShare() !== joined ||
      directory === undefined ||
      !equalBytes(directory.id, progress.directoryId)
    ) {
      return
    }
    this.#options.publish({
      ...this.#options.snapshot(),
      browse: {
        kind: 'loading',
        error: null,
        directoryName: directory.path.at(-1) ?? null,
        discoveredEntries: progress.discoveredEntries,
      },
    })
  }

  publishPage(page: BrowsePage): void {
    const joined = this.#options.currentJoinedShare()
    if (joined === undefined) return
    const projection = projectBrowsePage(page, joined.selection, this.#directories)
    this.#entries = projection.entries
    this.#options.publish({ ...this.#options.snapshot(), ...projection.snapshot })
  }

  pageMatches(directory: BrowseDirectory): boolean {
    return this.#page?.directory.idText === directory.idText
  }

  #sessionFor(joined: JoinedBrowserShare): BrowseSession {
    if (this.#browseSession?.joined === joined) {
      return this.#browseSession.session
    }
    this.#cancelBrowseSession(new DOMException('Browse share replaced', 'AbortError'))
    const session = joined.createBrowseSession()
    this.#browseSession = { joined, session }
    return session
  }

  #cancelBrowseSession(reason: unknown): void {
    const active = this.#browseSession
    if (active === undefined) return
    this.#browseSession = undefined
    active.session.cancel(reason)
  }

  #targetKey(
    joined: JoinedBrowserShare,
    route: readonly BrowseDirectory[],
    pageIndex: number,
  ): string {
    return JSON.stringify([
      joined.recoveryIdentity,
      route.map((candidate) => candidate.idText),
      pageIndex,
    ])
  }

  #isDuplicateNavigation(targetKey: string, explicitRetry: boolean): boolean {
    const pending = this.#pendingNavigation
    if (pending === undefined || this.#navigation?.signal.aborted !== false) return false
    // An in-flight retry for the same page subsumes a plain pagination click so
    // impatient clicks do not abort the retry and bounce back to cached failure.
    return pending.targetKey === targetKey && (!explicitRetry || pending.explicitRetry)
  }

  #canPublish(navigation: AbortController, joined: JoinedBrowserShare): boolean {
    return (
      this.#navigation === navigation &&
      this.#options.currentJoinedShare() === joined &&
      !this.#options.isDisposed()
    )
  }

  #settleNavigationFailure(
    navigation: AbortController,
    directory: BrowseDirectory,
    pageIndex: number,
    route: readonly BrowseDirectory[],
    error: unknown,
  ): void {
    if (this.#navigation !== navigation || navigation.signal.aborted || this.#options.isDisposed()) {
      return
    }
    const retryable =
      (error instanceof DirectoryFailureError && error.failure.retryable) ||
      (error instanceof RemoteOperationError && error.scope === 'directory' && error.retryable)
    this.#retryableBrowse = retryable ? Object.freeze({ directory, pageIndex, route }) : undefined
    this.#reportFailure(error, retryable)
    this.#options.publish({
      ...this.#options.snapshot(),
      phase: 'browsing',
      browse: { kind: 'failed', error: mapReceiverFailure(error, this.#options.publicError) },
      breadcrumbs: breadcrumbsFor(this.#directories),
      directoryRetryable: retryable,
    })
  }

  #reportFailure(error: unknown, retryable: boolean): void {
    try {
      this.#options.recordFailure?.({ stage: 'browse', error, retryable })
    } catch {
      // Diagnostic reporting cannot alter visible browse results.
    }
  }
}

function isValidPageIndex(index: number): boolean {
  return Number.isSafeInteger(index) && index >= 0
}
