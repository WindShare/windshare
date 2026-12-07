import {
  CatalogClientError,
  CatalogProtocolError,
  type CatalogClient,
} from '../catalog/client'
import { catalogNameCollisionKey, snapshotCatalogPath } from '../catalog/path-policy'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import {
  DiscoveryQueues,
  EMPTY_PATH,
  SelectionDiscoveryTracker,
  shouldTraverseDirectory,
  type DeferredDirectoryScan,
  type MissingSelectionTarget,
  type TraversableFrame,
} from './discovery-traversal'
import { catalogCapacityReason, isBrowserCatalogStoreExhausted } from './fault'

export type { MissingSelectionTarget } from './discovery-traversal'
export {
  inspectSelectionShape,
  type SelectionShape,
} from './shape-probe'

export type DiscoveryCatalog = Pick<
  CatalogClient,
  'loadDirectory' | 'page' | 'scanDirectoryUnordered' | 'failProtocol'
>

export interface DiscoveredDirectory {
  readonly kind: 'directory'
  readonly entry: Extract<CatalogEntry, { kind: 'directory' }>
  readonly sourcePath: readonly string[]
  readonly relativePath: readonly string[]
  readonly selected: boolean
}

export interface DiscoveredFile {
  readonly kind: 'file'
  readonly entry: Extract<CatalogEntry, { kind: 'file' }>
  readonly sourcePath: readonly string[]
  readonly relativePath: readonly string[]
}

export type DiscoveredItem = DiscoveredDirectory | DiscoveredFile

export interface DiscoveryCallbacks {
  readonly onDirectoryFailed?: (directoryId: string, error: unknown) => void
  readonly onOmittedEntries?: (count: bigint) => void
  readonly onFileDiscovered?: (file: DiscoveredFile) => void
  readonly onUnmatchedTargets?: (targets: readonly MissingSelectionTarget[]) => void
}

// Halt discovery only after consecutive permanent capacity failures with no
// healthy directory succeeding in between. A single oversized directory frees
// its transient sorting/staging memory on failure so healthy siblings still fit,
// while a genuinely saturated share stops without burning unbounded round-trips.
export const CONSECUTIVE_CAPACITY_FAILURE_LIMIT = 4

type CommittedDir = Awaited<ReturnType<CatalogClient['loadDirectory']>>

interface DiscoveryFrame extends TraversableFrame {
  readonly resume?: DeferredDirectoryScan
}

interface DiscoveryState {
  readonly selection: FrozenSelectionPolicy
  readonly tracker: SelectionDiscoveryTracker
  readonly visitedDirectories: Set<string>
  readonly claimedExplicitFiles: Set<string>
  readonly unselectedSiblingNames: Map<string, Set<string>>
  readonly queues: DiscoveryQueues<DiscoveryFrame>
  readonly rootPath: readonly string[]
  readonly signal: AbortSignal
  readonly callbacks: DiscoveryCallbacks
  consecutiveCapacityFailures: number
  traversalComplete: boolean
}

type DirectoryStepOutcome = 'continue' | 'stop'

/**
 * Progressively yields selected directories and files without scanning the entire
 * share before transfer begins.
 *
 * Selected directories commit via `loadDirectory` so full-namespace transfers retain
 * cross-page ownership/name checks, atomic budget rollback isolation, and pinned replay.
 * Unselected directories (single-file downloads, explicit multi-select, and unselected
 * ancestors of selected folders) stream via `scanDirectoryUnordered` with guided tail
 * deferral so cached pages resolve in 0 RTT without pulling or pinning full wide dirs.
 */
export async function* discoverSelection(
  descriptor: ShareDescriptor,
  catalog: DiscoveryCatalog,
  selection: FrozenSelectionPolicy,
  rootPath: readonly string[],
  signal: AbortSignal,
  callbacks: DiscoveryCallbacks = {},
): AsyncGenerator<DiscoveredItem, void> {
  const tracker = new SelectionDiscoveryTracker(selection, descriptor.syntheticRootId)
  const queues = new DiscoveryQueues<DiscoveryFrame>()
  const rootFrame: DiscoveryFrame = {
    id: descriptor.syntheticRoot,
    idText: descriptor.syntheticRootId,
    path: EMPTY_PATH,
    ancestry: [descriptor.syntheticRootId],
    selected: selection.directorySelected(descriptor.syntheticRootId, []),
  }
  queues.enqueue(rootFrame, tracker.isHintedDirectory(rootFrame.ancestry))

  const state: DiscoveryState = {
    selection,
    tracker,
    visitedDirectories: new Set<string>([descriptor.syntheticRootId]),
    claimedExplicitFiles: new Set<string>(),
    unselectedSiblingNames: new Map<string, Set<string>>(),
    queues,
    rootPath,
    signal,
    callbacks,
    consecutiveCapacityFailures: 0,
    traversalComplete: true,
  }

  while (true) {
    signal.throwIfAborted()
    const next = state.queues.next(state.tracker)
    if (next === undefined) break
    const outcome = next.frame.selected
      ? yield* discoverSelectedDirectory(catalog, state, next.frame)
      : yield* discoverUnselectedDirectory(catalog, state, next.frame, next.guided)
    if (outcome === 'stop') break
  }
  // Only report unmatched explicit targets once the entire reachable catalog
  // traversed cleanly; a skipped or stopped directory may still contain them.
  if (state.traversalComplete && !signal.aborted && state.tracker.hasRemainingTargets) {
    callbacks.onUnmatchedTargets?.(state.tracker.remainingTargets())
  }
}

async function* discoverSelectedDirectory(
  catalog: DiscoveryCatalog,
  state: DiscoveryState,
  current: DiscoveryFrame,
): AsyncGenerator<DiscoveredItem, DirectoryStepOutcome> {
  let committed: CommittedDir
  try {
    committed = await catalog.loadDirectory(current.id, { signal: state.signal })
  } catch (error) {
    return handleDirectoryFailure(state, current.idText, error)
  }
  state.consecutiveCapacityFailures = 0
  if (committed.omittedCount > 0n) {
    state.callbacks.onOmittedEntries?.(committed.omittedCount)
  }
  for (let pageIndex = 0; pageIndex < committed.pageCount; pageIndex++) {
    state.signal.throwIfAborted()
    const page = await catalog.page(committed, pageIndex, state.signal)
    for (const entry of page.entries) {
      state.signal.throwIfAborted()
      let emitted: DiscoveredItem | undefined
      try {
        emitted = classifyDiscoveryEntry(state, current, entry)
      } catch (error) {
        if (error instanceof CatalogProtocolError) {
          return await failDiscoveryProtocol(catalog, state, current.idText, error)
        }
        throw error
      }
      if (emitted !== undefined) yield* emitDiscoveredItem(state, emitted)
    }
  }
  return 'continue'
}

async function* discoverUnselectedDirectory(
  catalog: DiscoveryCatalog,
  state: DiscoveryState,
  current: DiscoveryFrame,
  guided: boolean,
): AsyncGenerator<DiscoveredItem, DirectoryStepOutcome> {
  const scannedPages = current.resume?.scannedPages ?? new Set<number>()
  const queuedGuidedChildren = new Set<string>()
  const emitted: DiscoveredItem[] = []
  let visitorError: unknown

  try {
    await catalog.scanDirectoryUnordered(
      current.id,
      page => {
        if (scannedPages.has(page.pageIndex)) return 'continue'
        scannedPages.add(page.pageIndex)
        try {
          collectUnselectedPageEntries(state, current, page, queuedGuidedChildren, emitted)
        } catch (error) {
          visitorError = error
          return 'stop'
        }
        if (!state.tracker.hasRemainingTargets) return 'stop'
        if (guided && state.tracker.canDeferDirectoryScan(current.ancestry, queuedGuidedChildren)) {
          deferUnselectedDirectory(current, scannedPages, page.pageCount, state.queues)
          return 'stop'
        }
        return 'continue'
      },
      { signal: state.signal },
    )
  } catch (error) {
    // Report the failure before yielding any partial matches so all-or-nothing
    // outputs abort immediately instead of transferring discarded members.
    const outcome = handleDirectoryFailure(state, current.idText, error)
    if (!state.signal.aborted) {
      yield* emitDiscoveredBatch(state, emitted)
    }
    return outcome
  }

  if (visitorError !== undefined) {
    if (visitorError instanceof CatalogProtocolError) {
      return await failDiscoveryProtocol(catalog, state, current.idText, visitorError)
    }
    throw visitorError
  }
  state.consecutiveCapacityFailures = 0
  yield* emitDiscoveredBatch(state, emitted)
  return 'continue'
}

function collectUnselectedPageEntries(
  state: DiscoveryState,
  current: DiscoveryFrame,
  page: CatalogPage,
  queuedGuidedChildren: Set<string>,
  emitted: DiscoveredItem[],
): void {
  for (const entry of page.entries) {
    state.signal.throwIfAborted()
    const item = classifyDiscoveryEntry(state, current, entry, queuedGuidedChildren)
    if (item !== undefined) emitted.push(item)
  }
}

function deferUnselectedDirectory(
  current: DiscoveryFrame,
  scannedPages: Set<number>,
  pageCount: number,
  queues: DiscoveryQueues<DiscoveryFrame>,
): void {
  if (scannedPages.size >= pageCount) return
  queues.deferFallback({
    id: current.id,
    idText: current.idText,
    path: current.path,
    ancestry: current.ancestry,
    selected: false,
    resume: { scannedPages, pageCount },
  })
}

async function failDiscoveryProtocol(
  catalog: DiscoveryCatalog,
  state: DiscoveryState,
  directoryIdText: string,
  error: CatalogProtocolError,
): Promise<never> {
  let protocolFailure: unknown
  try {
    await catalog.failProtocol(error)
    protocolFailure = new CatalogClientError('Authenticated catalog traffic violated its protocol', {
      cause: error,
    })
  } catch (failure) {
    protocolFailure = failure
  }
  handleDirectoryFailure(state, directoryIdText, protocolFailure)
  throw protocolFailure
}

function handleDirectoryFailure(
  state: DiscoveryState,
  directoryIdText: string,
  error: unknown,
): DirectoryStepOutcome {
  if (state.signal.aborted) throw error
  state.traversalComplete = false
  state.callbacks.onDirectoryFailed?.(directoryIdText, error)
  if (
    isRelayAccessDenied(error) ||
    error instanceof CatalogClientError ||
    error instanceof CatalogProtocolError
  ) {
    throw error
  }
  if (isBrowserCatalogStoreExhausted(error)) return 'stop'
  if (catalogCapacityReason(error) === undefined) return 'continue'
  state.consecutiveCapacityFailures += 1
  return state.consecutiveCapacityFailures >= CONSECUTIVE_CAPACITY_FAILURE_LIMIT
    ? 'stop'
    : 'continue'
}

function* emitDiscoveredBatch(
  state: DiscoveryState,
  items: readonly DiscoveredItem[],
): Generator<DiscoveredItem, void> {
  for (const item of items) {
    yield* emitDiscoveredItem(state, item)
  }
}

function* emitDiscoveredItem(
  state: DiscoveryState,
  item: DiscoveredItem,
): Generator<DiscoveredItem, void> {
  state.signal.throwIfAborted()
  if (item.kind === 'file') {
    state.callbacks.onFileDiscovered?.(item)
  }
  yield item
}

function classifyDiscoveryEntry(
  state: DiscoveryState,
  current: DiscoveryFrame,
  entry: CatalogEntry,
  queuedGuidedChildren?: Set<string>,
): DiscoveredItem | undefined {
  state.tracker.observe(entry)
  const sourcePath = snapshotCatalogPath([...current.path, entry.name])
  const selected = state.selection.selected(entry, current.ancestry)
  if (entry.kind === 'file') {
    if (!selected) return undefined
    claimEmittedFileIdentity(state, current, entry)
    const stripped = stripRootPath(sourcePath, state.rootPath)
    const relativePath = stripped.length > 0 ? stripped : Object.freeze([entry.name])
    return Object.freeze({ kind: 'file', entry, sourcePath, relativePath })
  }
  return classifyDirectoryEntry(state, current, entry, sourcePath, selected, queuedGuidedChildren)
}

function claimEmittedFileIdentity(
  state: DiscoveryState,
  current: DiscoveryFrame,
  entry: Extract<CatalogEntry, { kind: 'file' }>,
): void {
  // Unselected directories bypass CatalogPageStore's share-wide ownership map, so
  // guard explicit file targets (<= MAXIMUM_SELECTION_RULE_OVERRIDES) against
  // cross-page/cross-directory duplicate IDs, file/dir aliasing, and sibling collisions.
  if (state.visitedDirectories.has(entry.idText)) {
    throw new CatalogProtocolError('Catalog directory repeats a node identity')
  }
  if (!current.selected || state.tracker.isPositiveFileTarget(entry.idText)) {
    if (state.claimedExplicitFiles.has(entry.idText)) {
      throw new CatalogProtocolError('Catalog directory repeats a node identity')
    }
    state.claimedExplicitFiles.add(entry.idText)
  }
  if (!current.selected) {
    claimUnselectedSiblingName(state.unselectedSiblingNames, current.idText, entry.name)
  }
}

function classifyDirectoryEntry(
  state: DiscoveryState,
  current: DiscoveryFrame,
  entry: Extract<CatalogEntry, { kind: 'directory' }>,
  sourcePath: readonly string[],
  selected: boolean,
  queuedGuidedChildren?: Set<string>,
): DiscoveredDirectory | undefined {
  if (state.visitedDirectories.has(entry.idText) || state.claimedExplicitFiles.has(entry.idText)) {
    throw new CatalogProtocolError('Catalog directory repeats a node identity')
  }
  state.visitedDirectories.add(entry.idText)
  if (selected && !current.selected) {
    claimUnselectedSiblingName(state.unselectedSiblingNames, current.idText, entry.name)
  }
  if (shouldTraverseDirectory(state.selection, state.tracker, entry.idText, current.ancestry, selected)) {
    const childAncestry = [...current.ancestry, entry.idText]
    const hinted = state.tracker.isHintedDirectory(childAncestry)
    if (hinted) queuedGuidedChildren?.add(entry.idText)
    state.queues.enqueue({
      id: entry.id,
      idText: entry.idText,
      path: sourcePath,
      ancestry: childAncestry,
      selected,
    }, hinted)
  }
  return selected
    ? Object.freeze({
        kind: 'directory',
        entry,
        sourcePath,
        relativePath: stripRootPath(sourcePath, state.rootPath),
        selected: true,
      })
    : undefined
}

function claimUnselectedSiblingName(
  byDirectory: Map<string, Set<string>>,
  directoryIdText: string,
  name: string,
): void {
  const key = catalogNameCollisionKey(name)
  let names = byDirectory.get(directoryIdText)
  if (names === undefined) {
    names = new Set<string>()
    byDirectory.set(directoryIdText, names)
  }
  if (names.has(key)) {
    throw new CatalogProtocolError('Catalog directory repeats a portable sibling name')
  }
  names.add(key)
}

function stripRootPath(
  sourcePath: readonly string[],
  rootPath: readonly string[],
): readonly string[] {
  if (rootPath.length === 0 || sourcePath.length < rootPath.length) return sourcePath
  for (let index = 0; index < rootPath.length; index += 1) {
    if (sourcePath[index] !== rootPath[index]) return sourcePath
  }
  return Object.freeze(sourcePath.slice(rootPath.length))
}
