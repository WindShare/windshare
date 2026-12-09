import {
  CatalogClientError,
  DEFAULT_MAX_DISCOVERY_CLAIMED_NODES,
  type CatalogClient,
  type CatalogDiscoveryPageOwnership,
  type CatalogDiscoverySession,
} from '../catalog/client'
import { CatalogPageStoreError } from '../catalog/page-store'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import { resolveDiscoveryPathHints } from './discovery-path-hints'
import {
  buildChainFileSourcePath,
  createChildChainNode,
  createRootChainNode,
  directoryChainAncestry,
  directoryChainIdBytes,
  directoryChainSourcePath,
  DiscoveryQueues,
  SelectionDiscoveryTracker,
  shouldTraverseDirectory,
  stripDiscoveryRootPath,
  type DeferredDirectoryScan,
  type DirectoryChainNode,
  type MissingSelectionTarget,
  type QueueableDiscoveryFrame,
} from './discovery-traversal'
import { catalogCapacityReason, isBrowserCatalogStoreExhausted } from './fault'
import type { DiscoveryPathHint } from './selection'

export type { MissingSelectionTarget } from './discovery-traversal'
export type { DiscoveryPathHint } from './selection'
export {
  inspectSelectionShape,
  type SelectionShape,
} from './shape-probe'

export type DiscoveryCatalog = Pick<CatalogClient, 'createDiscoverySession'>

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

export interface DiscoveryOptions {
  /**
   * Non-authoritative source paths (for example from a persisted single-file
   * or single-folder download record) resolved via `session.findEntry` before
   * falling back to blind tree traversal on cold catalogs.
   */
  readonly pathHints?: readonly DiscoveryPathHint[]
  readonly maxUnselectedDirectories?: number
}

// Halt discovery only after consecutive permanent capacity failures with no
// healthy directory succeeding in between. A single oversized directory frees
// its transient sorting/staging memory on failure so healthy siblings still fit,
// while a genuinely saturated share stops without burning unbounded round-trips.
export const CONSECUTIVE_CAPACITY_FAILURE_LIMIT = 4

// Aligns discovery's own unselected directory budget with CatalogClient's
// bounded discovery ownership ceiling even when callers supply mock sessions.
export const DEFAULT_MAX_DISCOVERY_UNSELECTED_DIRECTORIES = DEFAULT_MAX_DISCOVERY_CLAIMED_NODES

type CommittedDir = Awaited<ReturnType<CatalogClient['loadDirectory']>>

interface DiscoveryFrame extends QueueableDiscoveryFrame {
  readonly node: DirectoryChainNode
  readonly resume?: DeferredDirectoryScan
}

interface DiscoveryState {
  readonly syntheticRoot: Uint8Array<ArrayBuffer>
  readonly syntheticRootId: string
  readonly selection: FrozenSelectionPolicy
  readonly tracker: SelectionDiscoveryTracker
  readonly visitedDirectories: Set<string>
  readonly emittedSelectedNodes: Set<string>
  readonly queues: DiscoveryQueues<DiscoveryFrame>
  readonly rootPath: readonly string[]
  readonly signal: AbortSignal
  readonly callbacks: DiscoveryCallbacks
  readonly maxUnselectedDirectories: number
  unselectedDirectoriesVisited: number
  consecutiveCapacityFailures: number
  traversalComplete: boolean
}

interface UnselectedPageOutcome {
  readonly skippedUnhintedChildren: boolean
  readonly capacityError?: unknown
  readonly visitorError?: unknown
}

type DirectoryStepOutcome = 'continue' | 'stop'

/**
 * Progressively yields selected directories and files without scanning the entire
 * share before transfer begins.
 *
 * Selected directories commit via `loadDirectory` so full-namespace transfers retain
 * cross-page ownership/name checks, atomic budget rollback isolation, and pinned replay.
 * Unselected directories (single-file downloads, explicit multi-select, and unselected
 * ancestors of selected folders) stream via `scanDirectoryUnordered` with guided sibling
 * deferral and bounded LIFO DFS fallback so cold walks never retain unbounded unrelated
 * directory state outside `MemoryCatalogPageStore`.
 */
export async function* discoverSelection(
  descriptor: ShareDescriptor,
  catalog: DiscoveryCatalog,
  selection: FrozenSelectionPolicy,
  rootPath: readonly string[],
  signal: AbortSignal,
  callbacks: DiscoveryCallbacks = {},
  options: DiscoveryOptions = {},
): AsyncGenerator<DiscoveredItem, void> {
  const maxUnselectedDirectories =
    options.maxUnselectedDirectories ?? DEFAULT_MAX_DISCOVERY_UNSELECTED_DIRECTORIES
  if (!Number.isSafeInteger(maxUnselectedDirectories) || maxUnselectedDirectories <= 0) {
    throw new RangeError('Catalog discovery unselected directory limit must be a positive safe integer')
  }

  const session = catalog.createDiscoverySession()
  const tracker = new SelectionDiscoveryTracker(selection, descriptor.syntheticRootId)
  const queues = new DiscoveryQueues<DiscoveryFrame>({
    fallbackOrder: 'lifo',
    ancestryOf: frame => directoryChainAncestry(frame.node),
  })
  const rootNode = createRootChainNode(descriptor.syntheticRootId)
  const rootSelected = selection.directorySelected(descriptor.syntheticRootId, [])

  const state: DiscoveryState = {
    syntheticRoot: descriptor.syntheticRoot,
    syntheticRootId: descriptor.syntheticRootId,
    selection,
    tracker,
    visitedDirectories: new Set<string>([descriptor.syntheticRootId]),
    emittedSelectedNodes: new Set<string>(),
    queues,
    rootPath,
    signal,
    callbacks,
    maxUnselectedDirectories,
    unselectedDirectoriesVisited: 0,
    consecutiveCapacityFailures: 0,
    traversalComplete: true,
  }

  if (!rootSelected && options.pathHints !== undefined && options.pathHints.length > 0 && tracker.hasRemainingTargets) {
    const hintOutcome = yield* resolveDiscoveryPathHints(
      session,
      createPathHintHooks(state),
      rootNode,
      options.pathHints,
    )
    if (hintOutcome === 'stop') return
  }

  if (rootSelected || tracker.hasRemainingTargets) {
    queues.enqueue(
      { node: rootNode, selected: rootSelected },
      tracker.isHintedDirectory([descriptor.syntheticRootId]),
    )
  }

  while (true) {
    signal.throwIfAborted()
    const next = state.queues.next(state.tracker)
    if (next === undefined) break
    const outcome = next.frame.selected
      ? yield* discoverSelectedDirectory(session, state, next.frame)
      : yield* discoverUnselectedDirectory(session, state, next.frame, next.guided)
    if (outcome === 'stop') break
  }
  // Only report unmatched explicit targets once the entire reachable catalog
  // traversed cleanly; a skipped or stopped directory may still contain them.
  if (state.traversalComplete && !signal.aborted && state.tracker.hasRemainingTargets) {
    callbacks.onUnmatchedTargets?.(state.tracker.remainingTargets())
  }
}

function createPathHintHooks(state: DiscoveryState) {
  return {
    syntheticRoot: state.syntheticRoot,
    selection: state.selection,
    tracker: state.tracker,
    visitedDirectories: state.visitedDirectories,
    emittedSelectedNodes: state.emittedSelectedNodes,
    signal: state.signal,
    enqueueSelectedDirectory: (node: DirectoryChainNode) => {
      state.queues.enqueue({ node, selected: true }, false)
    },
    makeFileItem: (entry: Extract<CatalogEntry, { kind: 'file' }>, sourcePath: readonly string[]) =>
      makeDiscoveredFile(entry, sourcePath, state.rootPath),
    makeDirectoryItem: (entry: Extract<CatalogEntry, { kind: 'directory' }>, sourcePath: readonly string[]) =>
      makeDiscoveredDirectory(entry, sourcePath, state.rootPath),
    emitItem: (item: DiscoveredItem) => emitDiscoveredItem(state, item),
    onDirectoryFailure: (directoryIdText: string, error: unknown) =>
      handleDirectoryFailure(state, directoryIdText, error),
  }
}

async function* discoverSelectedDirectory(
  session: CatalogDiscoverySession,
  state: DiscoveryState,
  current: DiscoveryFrame,
): AsyncGenerator<DiscoveredItem, DirectoryStepOutcome> {
  const ancestry = directoryChainAncestry(current.node)
  const currentId = directoryChainIdBytes(current.node, state.syntheticRoot)
  let committed: CommittedDir
  try {
    committed = await session.loadDirectory(currentId, { signal: state.signal })
  } catch (error) {
    return handleDirectoryFailure(state, current.node.idText, error)
  }
  state.consecutiveCapacityFailures = 0
  if (committed.omittedCount > 0n) {
    state.callbacks.onOmittedEntries?.(committed.omittedCount)
  }
  const fallbackChildren: DiscoveryFrame[] = []
  for (let pageIndex = 0; pageIndex < committed.pageCount; pageIndex++) {
    state.signal.throwIfAborted()
    const page = await session.page(committed, pageIndex, state.signal)
    for (const entry of page.entries) {
      state.signal.throwIfAborted()
      state.tracker.observe(entry)
      const selected = state.selection.selected(entry, ancestry)
      if (selected && state.emittedSelectedNodes.has(entry.idText)) continue
      const emitted = materializeDiscoveryEntry(
        state,
        current.node,
        ancestry,
        entry,
        selected,
        undefined,
        fallbackChildren,
      )
      if (emitted !== undefined) yield* emitDiscoveredItem(state, emitted)
    }
  }
  if (state.tracker.hasRemainingTargets) {
    state.queues.enqueueFallbackBatch(fallbackChildren)
  }
  return 'continue'
}

async function* discoverUnselectedDirectory(
  session: CatalogDiscoverySession,
  state: DiscoveryState,
  current: DiscoveryFrame,
  guided: boolean,
): AsyncGenerator<DiscoveredItem, DirectoryStepOutcome> {
  const scannedPages = current.resume?.scannedPages ?? new Set<number>()
  const queuedGuidedChildren = new Set<string>()
  const fallbackChildren: DiscoveryFrame[] = []
  const emitted: DiscoveredItem[] = []
  const ancestry = directoryChainAncestry(current.node)
  const currentId = directoryChainIdBytes(current.node, state.syntheticRoot)
  let lastPageCount = current.resume?.pageCount ?? 0
  let deferred = false
  let capacityError: unknown
  let visitorError: unknown

  try {
    await session.scanDirectoryUnordered(
      currentId,
      (page, ownership) => {
        lastPageCount = page.pageCount
        if (scannedPages.has(page.pageIndex)) return 'continue'
        const pageOutcome = collectUnselectedPageEntries(
          state,
          current.node,
          ancestry,
          guided,
          page,
          ownership,
          queuedGuidedChildren,
          fallbackChildren,
          emitted,
        )
        if (pageOutcome.capacityError !== undefined) {
          capacityError = pageOutcome.capacityError
          return 'stop'
        }
        if (pageOutcome.visitorError !== undefined) {
          visitorError = pageOutcome.visitorError
          return 'stop'
        }
        if (!pageOutcome.skippedUnhintedChildren) {
          scannedPages.add(page.pageIndex)
        }
        if (!state.tracker.hasRemainingTargets) return 'stop'
        if (guided && state.tracker.canDeferDirectoryScan(ancestry, queuedGuidedChildren)) {
          deferred = deferUnselectedDirectory(current.node, scannedPages, page.pageCount, state.queues)
          return 'stop'
        }
        return 'continue'
      },
      { signal: state.signal },
    )
  } catch (error) {
    session.completeDirectoryScan(current.node.idText)
    scannedPages.clear()
    // Report the failure before yielding any partial matches so all-or-nothing
    // outputs abort immediately instead of transferring discarded members.
    const outcome = handleDirectoryFailure(state, current.node.idText, error)
    if (outcome === 'continue' && !state.signal.aborted && state.tracker.hasRemainingTargets) {
      state.queues.enqueueFallbackBatch(fallbackChildren)
    }
    fallbackChildren.length = 0
    if (!state.signal.aborted) {
      yield* emitDiscoveredBatch(state, emitted)
    }
    return outcome
  }

  if (capacityError !== undefined) {
    session.completeDirectoryScan(current.node.idText)
    scannedPages.clear()
    fallbackChildren.length = 0
    const outcome = handleDirectoryFailure(state, current.node.idText, capacityError)
    if (!state.signal.aborted) {
      yield* emitDiscoveredBatch(state, emitted)
    }
    return outcome
  }
  if (visitorError !== undefined) {
    session.completeDirectoryScan(current.node.idText)
    throw visitorError
  }

  state.consecutiveCapacityFailures = 0
  if (!deferred && state.tracker.hasRemainingTargets && scannedPages.size < lastPageCount) {
    // Guided scanning skipped unhinted sibling folders; defer a fallback rescan
    // behind `#guided` so stale hints still recover without retaining siblings upfront.
    deferred = deferUnselectedDirectory(current.node, scannedPages, lastPageCount, state.queues)
  }
  if (!deferred) {
    session.completeDirectoryScan(current.node.idText)
    scannedPages.clear()
  }
  if (state.tracker.hasRemainingTargets) {
    state.queues.enqueueFallbackBatch(fallbackChildren)
  }
  fallbackChildren.length = 0
  yield* emitDiscoveredBatch(state, emitted)
  return 'continue'
}

type UnselectedEntryAction = 'claim' | 'skip' | 'defer-unhinted'

function classifyUnselectedEntry(
  state: DiscoveryState,
  ancestry: readonly string[],
  guided: boolean,
  entry: CatalogEntry,
  selected: boolean,
): UnselectedEntryAction {
  if (entry.kind === 'file') {
    return selected && !state.emittedSelectedNodes.has(entry.idText) ? 'claim' : 'skip'
  }
  if (!shouldTraverseDirectory(state.selection, state.tracker, entry.idText, ancestry, selected)) {
    // Skip unselected subdirectories once no further traversal is needed
    // (e.g. trailing entries on the same page after the final target matches)
    // so bounded discovery ownership only indexes active targets and folders.
    return 'skip'
  }
  if (entry.idText !== state.syntheticRootId && state.visitedDirectories.has(entry.idText)) {
    return 'skip'
  }
  if (
    !selected &&
    guided &&
    state.tracker.allRemainingTargetsHinted &&
    !state.tracker.isHintedChildDirectory(ancestry, entry.idText)
  ) {
    // Defer unhinted sibling folders while every remaining target carries an
    // active draft hint so cold guided scans retain O(1) unrelated state.
    return 'defer-unhinted'
  }
  return 'claim'
}

function collectUnselectedPageEntries(
  state: DiscoveryState,
  currentNode: DirectoryChainNode,
  ancestry: readonly string[],
  guided: boolean,
  page: CatalogPage,
  ownership: CatalogDiscoveryPageOwnership,
  queuedGuidedChildren: Set<string>,
  fallbackChildren: DiscoveryFrame[],
  emitted: DiscoveredItem[],
): UnselectedPageOutcome {
  let skippedUnhintedChildren = false
  for (const entry of page.entries) {
    state.signal.throwIfAborted()
    state.tracker.observe(entry)
    const selected = state.selection.selected(entry, ancestry)
    const action = classifyUnselectedEntry(state, ancestry, guided, entry, selected)
    if (action === 'skip') continue
    if (action === 'defer-unhinted') {
      skippedUnhintedChildren = true
      continue
    }
    // Protocol violations thrown by claimEntry propagate directly into
    // CatalogClient's scan guard rather than being captured as visitorError.
    ownership.claimEntry(entry)
    const error = tryMaterializeUnselectedEntry(
      state,
      currentNode,
      ancestry,
      entry,
      selected,
      queuedGuidedChildren,
      fallbackChildren,
      emitted,
    )
    if (error !== undefined) {
      return error instanceof CatalogPageStoreError && error.kind === 'resource-limit'
        ? { skippedUnhintedChildren, capacityError: error }
        : { skippedUnhintedChildren, visitorError: error }
    }
  }
  return { skippedUnhintedChildren }
}

function tryMaterializeUnselectedEntry(
  state: DiscoveryState,
  currentNode: DirectoryChainNode,
  ancestry: readonly string[],
  entry: CatalogEntry,
  selected: boolean,
  queuedGuidedChildren: Set<string>,
  fallbackChildren: DiscoveryFrame[],
  emitted: DiscoveredItem[],
): unknown {
  try {
    const item = materializeDiscoveryEntry(
      state,
      currentNode,
      ancestry,
      entry,
      selected,
      queuedGuidedChildren,
      fallbackChildren,
    )
    if (item !== undefined) emitted.push(item)
    return undefined
  } catch (error) {
    return error
  }
}

function deferUnselectedDirectory(
  node: DirectoryChainNode,
  scannedPages: Set<number>,
  pageCount: number,
  queues: DiscoveryQueues<DiscoveryFrame>,
): boolean {
  if (scannedPages.size >= pageCount) return false
  queues.deferFallback({
    node,
    selected: false,
    resume: { scannedPages, pageCount },
  })
  return true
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
    error instanceof CatalogClientError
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

function materializeDiscoveryEntry(
  state: DiscoveryState,
  currentNode: DirectoryChainNode,
  ancestry: readonly string[],
  entry: CatalogEntry,
  selected: boolean,
  queuedGuidedChildren?: Set<string>,
  fallbackChildren?: DiscoveryFrame[],
): DiscoveredItem | undefined {
  if (entry.kind === 'file') {
    if (!selected) return undefined
    const sourcePath = buildChainFileSourcePath(currentNode, entry.name)
    state.emittedSelectedNodes.add(entry.idText)
    return makeDiscoveredFile(entry, sourcePath, state.rootPath)
  }
  if (!shouldTraverseDirectory(state.selection, state.tracker, entry.idText, ancestry, selected)) {
    return undefined
  }
  if (state.visitedDirectories.has(entry.idText)) return undefined
  if (!selected) {
    requireUnselectedDirectoryBudget(state)
  }
  const childNode = createChildChainNode(currentNode, entry.idText, entry.name)
  state.visitedDirectories.add(entry.idText)
  if (!selected) {
    state.unselectedDirectoriesVisited += 1
  }
  const hinted = state.tracker.isHintedChildDirectory(ancestry, entry.idText)
  if (hinted) queuedGuidedChildren?.add(entry.idText)
  const frame: DiscoveryFrame = { node: childNode, selected }
  if (!hinted && !selected && fallbackChildren !== undefined) {
    fallbackChildren.push(frame)
  } else {
    state.queues.enqueue(frame, hinted)
  }
  if (!selected) return undefined
  state.emittedSelectedNodes.add(entry.idText)
  return makeDiscoveredDirectory(entry, directoryChainSourcePath(childNode), state.rootPath)
}

function requireUnselectedDirectoryBudget(state: DiscoveryState): void {
  if (state.unselectedDirectoriesVisited >= state.maxUnselectedDirectories) {
    throw new CatalogPageStoreError(
      'resource-limit',
      'Catalog discovery exceeded its unselected directory traversal budget',
      { storeExhausted: true },
    )
  }
}

function makeDiscoveredFile(
  entry: Extract<CatalogEntry, { kind: 'file' }>,
  sourcePath: readonly string[],
  rootPath: readonly string[],
): DiscoveredFile {
  const stripped = stripDiscoveryRootPath(sourcePath, rootPath)
  const relativePath = stripped.length > 0 ? stripped : Object.freeze([entry.name])
  return Object.freeze({ kind: 'file', entry, sourcePath, relativePath })
}

function makeDiscoveredDirectory(
  entry: Extract<CatalogEntry, { kind: 'directory' }>,
  sourcePath: readonly string[],
  rootPath: readonly string[],
): DiscoveredDirectory {
  return Object.freeze({
    kind: 'directory',
    entry,
    sourcePath,
    relativePath: stripDiscoveryRootPath(sourcePath, rootPath),
    selected: true,
  })
}
