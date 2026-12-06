import { encodeBase64Url, equalBytes } from '../crypto/bytes'
import { CborError } from '../protocol/cbor'
import type {
  CatalogEntry,
  CatalogObject,
  CatalogPage,
  CatalogPageRequest,
  DirectoryFailure,
  ShareDescriptor,
} from './records'
import {
  decodeCatalogPayload,
  CATALOG_DIRECTORY_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
} from './records'
import {
  CatalogPageStoreError,
  type CachedDirectoryFailure,
  type CatalogPageStore,
  type CommittedDirectory,
} from './page-store'
import { CatalogPageSlotPool, runBoundedPagePipeline } from './page-pipeline'
import { validateCatalogPageOrder } from './root-preload'

// Byte-limited pages need not be full; every nonterminal page still owns an entry.
export const MAXIMUM_DIRECTORY_PAGES = CATALOG_DIRECTORY_ENTRIES
export const MAXIMUM_CATALOG_SPOOL_BYTES = 256 * 1024 * 1024
export const MAXIMUM_CONCURRENT_DIRECTORY_LOADS = 4

export interface CatalogScanProgress {
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly attemptId: Uint8Array<ArrayBuffer>
  readonly discoveredEntries: bigint
}

export type CatalogScanProgressListener = (progress: CatalogScanProgress) => void

export interface CatalogOperationClient {
  fetchPage(
    request: CatalogPageRequest,
    signal: AbortSignal,
    onProgress?: CatalogScanProgressListener,
  ): Promise<Uint8Array>
  failProtocol?(reason: unknown): Promise<void>
}

export interface CatalogClientOptions {
  readonly descriptor: ShareDescriptor
  readonly operations: CatalogOperationClient
  readonly store: CatalogPageStore
  readonly storageIdentity?: string
  readonly now?: () => number
  /**
   * Bounds concurrent directory loads (`loadDirectory`) and sets the
   * page-pipeline window budget (`speculativeLimit = limit - 1` when `limit > 2`).
   * Primary page fetches (page 0 and actively awaited pipeline head pages)
   * bypass speculative throttling for liveness and single-RTT interactivity, so
   * transient in-flight `fetchPage` calls may briefly exceed this value under
   * concurrent multi-directory loads while speculative lookahead pauses.
   */
  readonly maximumConcurrentLoads?: number
}

interface ActiveCatalogOperation {
  readonly controller: AbortController
  readonly promise: Promise<CommittedDirectory>
}

interface DirectoryLoadCall extends ActiveCatalogOperation {
  waiters: number
}

export class DirectoryFailureError extends Error {
  readonly failure: DirectoryFailure

  constructor(failure: DirectoryFailure) {
    super(`Directory scan failed with authenticated code 0x${failure.code.toString(16)}`)
    this.name = 'DirectoryFailureError'
    this.failure = failure
  }
}

export class CatalogClientError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'CatalogClientError'
  }
}

class CatalogProtocolViolation {
  readonly reason: unknown

  constructor(reason: unknown) {
    this.reason = reason
  }
}

/**
 * A committed directory is spooled page-by-page. Callers receive only a compact
 * handle, so a million-child directory cannot become one browser array.
 */
export class CatalogClient {
  readonly #descriptor: ShareDescriptor
  readonly #operations: CatalogOperationClient
  readonly #store: CatalogPageStore
  readonly #storageIdentity: string
  readonly #now: () => number
  readonly #maximumConcurrentLoads: number
  readonly #pageSlots: CatalogPageSlotPool
  readonly #inflight = new Map<string, DirectoryLoadCall>()
  readonly #progressListeners = new Set<CatalogScanProgressListener>()
  // Tracked outside #inflight so local preload commits do not consume remote
  // directory-load slots or coalesce unrelated callers onto preload-only errors,
  // while still serializing on withCatalogLoadLock and delaying store close().
  #activeRootAdmission: ActiveCatalogOperation | undefined
  #closed = false

  constructor(options: CatalogClientOptions) {
    const maximum = options.maximumConcurrentLoads ?? MAXIMUM_CONCURRENT_DIRECTORY_LOADS
    if (!Number.isSafeInteger(maximum) || maximum <= 0 || maximum > MAXIMUM_CONCURRENT_DIRECTORY_LOADS) {
      throw new RangeError('Catalog concurrent-load limit exceeds the protocol-session budget')
    }
    this.#descriptor = options.descriptor
    this.#operations = options.operations
    this.#store = options.store
    this.#storageIdentity = options.storageIdentity ?? options.descriptor.shareInstanceId
    this.#now = options.now ?? (() => Date.now())
    this.#maximumConcurrentLoads = maximum
    this.#pageSlots = new CatalogPageSlotPool(maximum)
  }

  /**
   * Commits an already-authenticated single-page synthetic root delivered in
   * ServerHello so initial root browsing and single-folder entry skip the
   * first LIST_CHILDREN round trip. Refuses to overwrite an already-committed
   * or in-flight root directory.
   */
  async admitPreloadedRootPage(
    page: CatalogPage,
    options: { readonly signal?: AbortSignal } = {},
  ): Promise<CommittedDirectory> {
    this.#requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(this.#descriptor.syntheticRoot, 'directory ID')
    if (
      !equalBytes(page.shareInstance, this.#descriptor.shareInstance) ||
      !equalBytes(page.directoryId, this.#descriptor.syntheticRoot) ||
      page.directoryIdText !== directoryIdText ||
      page.pageIndex !== 0 ||
      page.pageCount !== 1 ||
      !page.terminal
    ) {
      return await this.#failProtocol(
        new CatalogClientError('Preloaded synthetic-root page does not match share identity'),
      )
    }
    if (this.#inflight.has(directoryIdText) || this.#activeRootAdmission !== undefined) {
      throw new CatalogClientError('Preloaded synthetic-root directory is already loaded or in progress')
    }
    const controller = new AbortController()
    const promise = this.#admitPreloadedRootExclusive(
      page,
      directoryIdText,
      controller.signal,
    ).finally(() => {
      if (this.#activeRootAdmission?.controller === controller) {
        this.#activeRootAdmission = undefined
      }
    })
    this.#activeRootAdmission = { controller, promise }
    try {
      return await awaitWithAbort(promise, options.signal)
    } finally {
      if (options.signal?.aborted && !controller.signal.aborted) {
        controller.abort(
          options.signal.reason ?? new DOMException('Operation aborted', 'AbortError'),
        )
      }
    }
  }

  async loadDirectory(
    directoryId: Uint8Array,
    options: { readonly signal?: AbortSignal; readonly explicitRetry?: boolean } = {},
  ): Promise<CommittedDirectory> {
    this.#requireOpen()
    options.signal?.throwIfAborted()
    const directoryIdText = identityText(directoryId, 'directory ID')
    const committed = await this.#store.loadDirectory(directoryIdText)
    this.#requireOpen()
    options.signal?.throwIfAborted()
    if (committed !== undefined) return committed
    const explicitRetry = options.explicitRetry ?? false
    const cachedFailure = await this.#store.loadFailure(directoryIdText)
    this.#requireOpen()
    options.signal?.throwIfAborted()
    if (cachedFailure !== undefined) this.#admitRetry(cachedFailure, explicitRetry)

    let call = this.#inflight.get(directoryIdText)
    if (call === undefined) {
      if (this.#inflight.size >= this.#maximumConcurrentLoads) {
        throw new CatalogClientError('Catalog directory-load budget is exhausted')
      }
      const controller = new AbortController()
      const promise = this.#loadExclusive(
        directoryId.slice(),
        directoryIdText,
        explicitRetry,
        controller.signal,
      )
        .finally(() => this.#inflight.delete(directoryIdText))
      call = { controller, promise, waiters: 0 }
      this.#inflight.set(directoryIdText, call)
    }
    call.waiters += 1
    try {
      return await awaitWithAbort(call.promise, options.signal)
    } finally {
      call.waiters -= 1
      if (call.waiters === 0 && this.#inflight.get(directoryIdText) === call) {
        call.controller.abort(new DOMException('Last catalog waiter left', 'AbortError'))
      }
    }
  }

  async *pages(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogPage> {
    this.#requireOpen()
    signal?.throwIfAborted()
    for (let pageIndex = 0; pageIndex < directory.pageCount; pageIndex += 1) {
      this.#requireOpen()
      signal?.throwIfAborted()
      const page = await this.#store.loadPage(directory, pageIndex)
      this.#requireOpen()
      signal?.throwIfAborted()
      if (page === undefined) {
        throw new CatalogClientError('Committed catalog directory is missing a page')
      }
      yield page
    }
  }

  subscribeScanProgress(listener: CatalogScanProgressListener): () => void {
    this.#requireOpen()
    this.#progressListeners.add(listener)
    return () => this.#progressListeners.delete(listener)
  }

  async page(
    directory: CommittedDirectory,
    pageIndex: number,
    signal?: AbortSignal,
  ): Promise<CatalogPage> {
    this.#requireOpen()
    signal?.throwIfAborted()
    if (!Number.isSafeInteger(pageIndex) || pageIndex < 0 || pageIndex >= directory.pageCount) {
      throw new RangeError('Catalog page index is outside the committed directory')
    }
    const page = await this.#store.loadPage(directory, pageIndex)
    this.#requireOpen()
    signal?.throwIfAborted()
    if (page === undefined) {
      throw new CatalogClientError('Committed catalog directory is missing a page')
    }
    return page
  }

  async *entries(
    directory: CommittedDirectory,
    signal?: AbortSignal,
  ): AsyncGenerator<CatalogEntry> {
    for await (const page of this.pages(directory, signal)) {
      for (const entry of page.entries) {
        signal?.throwIfAborted()
        yield entry
      }
    }
  }

  close(): void {
    if (this.#closed) return
    this.#closed = true
    const operations: ActiveCatalogOperation[] = [...this.#inflight.values()]
    if (this.#activeRootAdmission !== undefined) {
      operations.push(this.#activeRootAdmission)
      this.#activeRootAdmission = undefined
    }
    for (const operation of operations) {
      operation.controller.abort(new DOMException('Catalog client closed', 'AbortError'))
    }
    this.#inflight.clear()
    this.#progressListeners.clear()
    if (operations.length === 0) {
      this.#store.close()
      return
    }
    // An operation is allowed to ignore AbortSignal at the transport boundary
    // or suspend across async store steps. Keep storage alive until every
    // active operation observes cancellation and removes staged authority;
    // closing the store first would make cleanup fail.
    Promise.allSettled(operations.map((operation) => operation.promise))
      .then(() => this.#store.close())
      .catch(() => undefined)
  }

  async #commitDirectory(
    directoryIdText: string,
    signal: AbortSignal,
    populate: (
      acceptPage: (
        page: CatalogPage,
        generation: Uint8Array,
        expectedPageCount: number,
      ) => Promise<void>,
    ) => Promise<{
      readonly terminalPage: CatalogPage
      readonly expectedPageCount: number
    }>,
  ): Promise<CommittedDirectory> {
    await this.#store.begin(directoryIdText)
    let previousCommitment = new Uint8Array(32)
    let previousName: Uint8Array<ArrayBuffer> | undefined
    let entryCount = 0
    let spoolBytes = 0
    const acceptPage = async (
      page: CatalogPage,
      generation: Uint8Array,
      expectedPageCount: number,
    ): Promise<void> => {
      signal.throwIfAborted()
      spoolBytes += page.encodedBytes
      if (spoolBytes > MAXIMUM_CATALOG_SPOOL_BYTES) {
        throw new CatalogProtocolViolation(
          new CatalogClientError('Catalog payload exceeded its spool admission'),
        )
      }
      const validated = this.#validatePage(
        page,
        generation,
        expectedPageCount,
        previousCommitment,
        previousName,
        entryCount,
      )
      previousName = validated.previousName
      entryCount = validated.entryCount
      await this.#stageAuthenticatedPage(page, signal)
      previousCommitment = page.objectCommitment.slice()
    }
    try {
      try {
        signal.throwIfAborted()
        const { terminalPage, expectedPageCount } = await populate(acceptPage)
        if (!terminalPage.terminal) {
          throw new CatalogProtocolViolation(
            new CatalogClientError('Catalog directory has no terminal page within its limit'),
          )
        }
        const committed = Object.freeze({
          directoryIdText,
          generationText: terminalPage.generationText,
          directoryId: terminalPage.directoryId.slice(),
          generation: terminalPage.generation.slice(),
          pageCount: expectedPageCount,
          entryCount,
          omittedCount: terminalPage.omittedCount,
          terminalCommitment: terminalPage.objectCommitment.slice(),
        })
        signal.throwIfAborted()
        await this.#store.commit(committed)
        // Commit publishes the directory to every receiver sharing this store.
        // A late cancellation may stop this caller, but must not revoke pages
        // another receiver can already have observed through the committed handle.
        return committed
      } catch (error) {
        if (error instanceof CatalogProtocolViolation) {
          return await this.#failProtocol(error.reason)
        }
        throw error
      }
    } catch (error) {
      if (error instanceof DirectoryFailureError) {
        const cached = this.#cachedFailure(error.failure)
        await this.#store.storeFailure(cached).catch((persistenceError: unknown) => {
          throw new AggregateError(
            [error, persistenceError],
            'Authenticated directory failure could not be persisted',
            { cause: error },
          )
        })
      } else {
        await this.#store.abort(directoryIdText).catch((cleanupError: unknown) => {
          throw new AggregateError([error, cleanupError], 'Catalog failure and staging cleanup failed', { cause: error })
        })
      }
      throw error
    }
  }

  async #loadRemote(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    return this.#commitDirectory(directoryIdText, signal, async (acceptPage) => {
      const firstRequest: CatalogPageRequest = { directoryId, pageIndex: 0 }
      const releaseFirstSlot = this.#pageSlots.acquirePrimary()
      let first: CatalogObject
      try {
        first = await this.#fetchAndDecodePage(firstRequest, signal)
      } finally {
        releaseFirstSlot()
      }
      signal.throwIfAborted()
      if (first.kind === 'failure') {
        throw new DirectoryFailureError(first.failure)
      }
      const firstPage = first.page
      const generation = firstPage.generation.slice()
      const expectedPageCount = firstPage.pageCount
      if (expectedPageCount > MAXIMUM_DIRECTORY_PAGES) {
        throw new CatalogProtocolViolation(
          new CatalogClientError('Catalog directory exceeds its page limit'),
        )
      }
      let terminalPage = firstPage
      await acceptPage(firstPage, generation, expectedPageCount)
      if (expectedPageCount > 1) {
        await runBoundedPagePipeline({
          pageCount: expectedPageCount,
          slots: this.#pageSlots,
          signal,
          fetchPage: (pageIndex, workerSignal) =>
            this.#fetchAndDecodePage({ directoryId, generation, pageIndex }, workerSignal),
          consumePage: async (_pageIndex, opened) => {
            signal.throwIfAborted()
            if (opened.kind !== 'page') {
              throw new CatalogProtocolViolation(
                new CatalogClientError('Unexpected directory failure on continuation page'),
              )
            }
            await acceptPage(opened.page, generation, expectedPageCount)
            terminalPage = opened.page
          },
        })
      }
      return { terminalPage, expectedPageCount }
    })
  }

  async #fetchAndDecodePage(
    request: CatalogPageRequest,
    signal: AbortSignal,
  ): Promise<CatalogObject> {
    const payload = await this.#operations.fetchPage(
      request,
      signal,
      (progress) => this.#publishScanProgress(progress),
    )
    signal.throwIfAborted()
    if (payload.byteLength === 0 || payload.byteLength > MAX_CATALOG_PAYLOAD_BYTES) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog payload exceeded its spool admission'),
      )
    }
    try {
      const opened = await decodeCatalogPayload(payload, this.#descriptor, request)
      signal.throwIfAborted()
      return opened
    } catch (error) {
      signal.throwIfAborted()
      if (error instanceof CborError) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
  }

  async #stageAuthenticatedPage(page: CatalogPage, signal: AbortSignal): Promise<void> {
    try {
      await this.#store.stage(page)
    } catch (error) {
      if (
        error instanceof CatalogPageStoreError &&
        error.kind === 'authenticated-ownership'
      ) {
        throw new CatalogProtocolViolation(error)
      }
      throw error
    }
    signal.throwIfAborted()
  }

  #validatePage(
    page: CatalogPage,
    generation: Uint8Array,
    expectedPageCount: number,
    previousCommitment: Uint8Array,
    previousName: Uint8Array<ArrayBuffer> | undefined,
    previousEntryCount: number,
  ): {
    readonly previousName: Uint8Array<ArrayBuffer> | undefined
    readonly entryCount: number
  } {
    if (
      !equalBytes(page.generation, generation) ||
      page.pageCount !== expectedPageCount ||
      !equalBytes(page.previousCommitment, previousCommitment)
    ) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog page chain has a gap or generation splice'),
      )
    }
    if (page.entries.some((entry) => entry.idText === this.#descriptor.syntheticRootId)) {
      // Every ordinary node is claimed by exactly one parent entry. The
      // synthetic root has no parent, so accepting it as a child would create
      // the only identity cycle that page-store ownership cannot arbitrate.
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog entry reuses the synthetic-root identity'),
      )
    }
    let nextName: Uint8Array<ArrayBuffer> | undefined
    try {
      nextName = validateCatalogPageOrder(page.entries, previousName)
    } catch (error) {
      throw new CatalogProtocolViolation(error)
    }
    const entryCount = previousEntryCount + page.entries.length
    if (entryCount > CATALOG_DIRECTORY_ENTRIES) {
      throw new CatalogProtocolViolation(
        new CatalogClientError('Catalog directory exceeds its entry limit'),
      )
    }
    return { previousName: nextName, entryCount }
  }

  async #admitPreloadedRootExclusive(
    page: CatalogPage,
    directoryIdText: string,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    return withCatalogLoadLock(this.#lockIdentity(directoryIdText), signal, async () => {
      this.#requireOpen()
      signal.throwIfAborted()
      const committed = await this.#store.loadDirectory(directoryIdText)
      signal.throwIfAborted()
      const cachedFailure = committed === undefined
        ? await this.#store.loadFailure(directoryIdText)
        : undefined
      signal.throwIfAborted()
      if (committed !== undefined || cachedFailure !== undefined) {
        throw new CatalogClientError(
          'Preloaded synthetic-root directory is already loaded or in progress',
        )
      }
      return this.#commitDirectory(directoryIdText, signal, async (acceptPage) => {
        await acceptPage(page, page.generation, 1)
        return { terminalPage: page, expectedPageCount: 1 }
      })
    })
  }

  async #loadExclusive(
    directoryId: Uint8Array<ArrayBuffer>,
    directoryIdText: string,
    explicitRetry: boolean,
    signal: AbortSignal,
  ): Promise<CommittedDirectory> {
    return withCatalogLoadLock(this.#lockIdentity(directoryIdText), signal, async () => {
      this.#requireOpen()
      signal.throwIfAborted()
      // Another receiver may have committed while this tab waited for the
      // capability-scoped directory lock.
      const committed = await this.#store.loadDirectory(directoryIdText)
      signal.throwIfAborted()
      if (committed !== undefined) return committed
      const cachedFailure = await this.#store.loadFailure(directoryIdText)
      signal.throwIfAborted()
      if (cachedFailure !== undefined) this.#admitRetry(cachedFailure, explicitRetry)
      return this.#loadRemote(directoryId, directoryIdText, signal)
    })
  }

  #lockIdentity(directoryIdText: string): string {
    return JSON.stringify([
      'windshare:v2:catalog',
      this.#storageIdentity,
      directoryIdText,
    ])
  }

  #admitRetry(cached: CachedDirectoryFailure, explicitRetry: boolean): void {
    if (
      !cached.failure.retryable ||
      !explicitRetry ||
      cached.retryAtMilliseconds === null ||
      this.#now() < cached.retryAtMilliseconds
    ) {
      throw new DirectoryFailureError(cached.failure)
    }
  }

  #cachedFailure(failure: DirectoryFailure): CachedDirectoryFailure {
    const retryAtMilliseconds = failure.retryable
      ? this.#now() + (failure.retryAfterMilliseconds ?? 0)
      : null
    return Object.freeze({ failure, retryAtMilliseconds })
  }

  #publishScanProgress(progress: CatalogScanProgress): void {
    for (const listener of this.#progressListeners) {
      try {
        // Typed arrays remain mutable even inside a frozen object. Each listener
        // receives fresh identities so one UI consumer cannot corrupt another,
        // and listener failures never become authenticated protocol failures.
        listener(Object.freeze({
          directoryId: progress.directoryId.slice(),
          attemptId: progress.attemptId.slice(),
          discoveredEntries: progress.discoveredEntries,
        }))
      } catch {
        // Catalog ownership and operation cleanup are independent of observers.
      }
    }
  }

  async #failProtocol(reason: unknown): Promise<never> {
    await this.#operations.failProtocol?.(reason)
    throw new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: reason,
    })
  }

  #requireOpen(): void {
    if (this.#closed) throw new CatalogClientError('Catalog client is closed')
  }
}

function identityText(value: Uint8Array, label: string): string {
  if (value.byteLength !== 16 || !value.some((item) => item !== 0)) {
    throw new TypeError(`${label} must be a nonzero 16-byte identity`)
  }
  return encodeBase64Url(value)
}

function awaitWithAbort<T>(promise: Promise<T>, signal: AbortSignal | undefined): Promise<T> {
  if (signal === undefined) return promise
  signal.throwIfAborted()
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(signal.reason ?? new DOMException('Operation aborted', 'AbortError'))
    signal.addEventListener('abort', abort, { once: true })
    promise.then(
      (value) => {
        signal.removeEventListener('abort', abort)
        resolve(value)
      },
      (error: unknown) => {
        signal.removeEventListener('abort', abort)
        reject(error)
      },
    )
  })
}

const PROCESS_CATALOG_LOAD_TAILS = new Map<string, Promise<void>>()

export async function withCatalogLoadLock<T>(
  identity: string,
  signal: AbortSignal,
  operation: () => Promise<T>,
): Promise<T> {
  signal.throwIfAborted()
  const previous = PROCESS_CATALOG_LOAD_TAILS.get(identity) ?? Promise.resolve()
  let release!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const tail = previous.catch(() => undefined).then(() => gate)
  PROCESS_CATALOG_LOAD_TAILS.set(identity, tail)
  tail.then(() => {
    if (PROCESS_CATALOG_LOAD_TAILS.get(identity) === tail) {
      PROCESS_CATALOG_LOAD_TAILS.delete(identity)
    }
  }).catch(() => undefined)
  try {
    await awaitWithAbort(previous.catch(() => undefined), signal)
    signal.throwIfAborted()
    return await operation()
  } finally {
    release()
  }
}
