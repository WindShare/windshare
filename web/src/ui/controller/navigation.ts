import { DirectoryFailureError, type CatalogScanProgress } from '../../catalog/client'
import type { CatalogEntry } from '../../catalog/records'
import { RemoteOperationError } from '../../content/session-operations'
import { equalBytes } from '../../crypto/bytes'
import type { FailureReporter } from '../../application/diagnostics/receive-trace'
import type {
  BrowseDirectory,
  BrowsePage,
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
  #prefetch: { readonly key: string; readonly controller: AbortController } | undefined
  #pendingNavigationKey: string | undefined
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
    this.#cancelPrefetch(reason)
    this.#pendingNavigationKey = undefined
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
    if (directory === undefined || index < 0 || index >= this.#options.snapshot().pageCount) return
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
    const navigationKey = this.#navigationKey(joined, candidateRoute, pageIndex, explicitRetry)
    if (this.#isDuplicateNavigation(navigationKey)) return

    this.#navigation?.abort(new DOMException('A newer browse request replaced this one', 'AbortError'))
    const targetPrefetchKey = this.#prefetchKey(joined, directory, pageIndex)
    const adoptedPrefetch = !explicitRetry && this.#prefetch?.key === targetPrefetchKey
      ? this.#prefetch
      : undefined
    if (adoptedPrefetch === undefined) {
      this.#cancelPrefetch(new DOMException('A newer browse request replaced this one', 'AbortError'))
    }
    const navigation = new AbortController()
    if (adoptedPrefetch !== undefined) {
      // Keep matching in-flight prefetch alive so joined.page joins its RPC,
      // while ensuring cancellation of this navigation aborts it too.
      navigation.signal.addEventListener('abort', () => {
        if (this.#prefetch === adoptedPrefetch) {
          this.#cancelPrefetch(navigation.signal.reason)
        }
      }, { once: true })
    }
    this.#navigation = navigation
    this.#pendingNavigationKey = navigationKey
    this.#loadingDirectory = directory
    const hasCachedPage = !explicitRetry && joined.peekCachedPage?.(directory, pageIndex) !== undefined
    if (!hasCachedPage) {
      this.#options.publish({
        ...this.#options.snapshot(),
        browse: { kind: 'loading', directoryName: directory.path.at(-1) ?? null, error: null },
        directoryRetryable: false,
      })
    }
    let committedPage: BrowsePage | undefined
    try {
      const page = await joined.page(directory, pageIndex, {
        signal: navigation.signal,
        explicitRetry,
      })
      navigation.signal.throwIfAborted()
      if (!this.#canPublish(navigation, joined)) return
      // Route, page, rows, and breadcrumbs publish atomically so stale pages stay invisible.
      this.#directories = [...candidateRoute]
      this.#page = page
      this.#options.onPageCommitted?.(page)
      this.#retryableBrowse = undefined
      this.publishPage(page)
      committedPage = page
    } catch (error) {
      this.#settleNavigationFailure(navigation, directory, pageIndex, candidateRoute, error)
    } finally {
      if (this.#prefetch === adoptedPrefetch) this.#prefetch = undefined
      if (this.#navigation === navigation) {
        this.#loadingDirectory = undefined
        this.#pendingNavigationKey = undefined
        this.#navigation = undefined
      }
    }
    if (
      committedPage !== undefined &&
      committedPage.pageIndex + 1 < committedPage.pageCount &&
      this.#page === committedPage &&
      this.#options.currentJoinedShare() === joined &&
      !this.#options.isDisposed()
    ) {
      this.#scheduleNextPagePrefetch(joined, directory, committedPage.pageIndex + 1)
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

  #navigationKey(
    joined: JoinedBrowserShare,
    route: readonly BrowseDirectory[],
    pageIndex: number,
    explicitRetry: boolean,
  ): string {
    return JSON.stringify([
      joined.recoveryIdentity,
      route.map((candidate) => candidate.idText),
      pageIndex,
      explicitRetry,
    ])
  }

  #prefetchKey(joined: JoinedBrowserShare, directory: BrowseDirectory, pageIndex: number): string {
    return JSON.stringify([joined.recoveryIdentity, directory.idText, pageIndex])
  }

  #cancelPrefetch(reason: unknown): void {
    const active = this.#prefetch
    if (active === undefined) return
    this.#prefetch = undefined
    active.controller.abort(reason)
  }

  #scheduleNextPagePrefetch(
    joined: JoinedBrowserShare,
    directory: BrowseDirectory,
    pageIndex: number,
  ): void {
    const key = this.#prefetchKey(joined, directory, pageIndex)
    if (this.#prefetch?.key === key) return
    this.#cancelPrefetch(new DOMException('Superseded by newer page prefetch', 'AbortError'))
    const controller = new AbortController()
    const next = { key, controller }
    this.#prefetch = next
    joined.prefetchPage(directory, pageIndex, controller.signal)
      .catch(() => undefined)
      .finally(() => {
        if (this.#prefetch === next) this.#prefetch = undefined
      })
  }

  #isDuplicateNavigation(key: string): boolean {
    return this.#pendingNavigationKey === key && this.#navigation?.signal.aborted === false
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
