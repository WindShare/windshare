import type { CatalogClient } from '../catalog/client'
import { snapshotCatalogPath } from '../catalog/path-policy'
import type { CatalogEntry, ShareDescriptor } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import {
  DiscoveryQueues,
  EMPTY_PATH,
  SelectionDiscoveryTracker,
  shouldTraverseDirectory,
  type MissingSelectionTarget,
  type TraversableFrame,
} from './discovery-traversal'
import { catalogCapacityReason, isBrowserCatalogStoreExhausted } from './fault'

export type { MissingSelectionTarget } from './discovery-traversal'
export {
  inspectSelectionShape,
  SHAPE_EXACT_FLAT_PAGE_LIMIT,
  type SelectionShape,
} from './shape-probe'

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
type DiscoveryFrame = TraversableFrame

/**
 * Progressively yields selected directories and files without scanning the entire
 * share before transfer begins.
 */
export async function* discoverSelection(
  descriptor: ShareDescriptor,
  catalog: CatalogClient,
  selection: FrozenSelectionPolicy,
  rootPath: readonly string[],
  signal: AbortSignal,
  callbacks: DiscoveryCallbacks = {},
): AsyncGenerator<DiscoveredItem, void> {
  const tracker = new SelectionDiscoveryTracker(selection, descriptor.syntheticRootId)
  const visited = new Set<string>([descriptor.syntheticRootId])
  const queues = new DiscoveryQueues<DiscoveryFrame>()
  const rootFrame: DiscoveryFrame = {
    id: descriptor.syntheticRoot,
    idText: descriptor.syntheticRootId,
    path: EMPTY_PATH,
    ancestry: [descriptor.syntheticRootId],
    selected: selection.directorySelected(descriptor.syntheticRootId, []),
  }
  queues.enqueue(rootFrame, tracker.isHintedDirectory(rootFrame.ancestry))

  let consecutiveCapacityFailures = 0
  let traversalComplete = true
  while (true) {
    signal.throwIfAborted()
    const next = queues.next(tracker)
    if (next === undefined) break
    const current = next.frame
    const outcome = await loadDiscoveryDirectory(
      catalog,
      current,
      signal,
      callbacks,
      consecutiveCapacityFailures,
    )
    if (outcome.kind === 'stop') {
      traversalComplete = false
      break
    }
    if (outcome.kind === 'skip') {
      traversalComplete = false
      consecutiveCapacityFailures = outcome.consecutiveCapacityFailures
      continue
    }
    consecutiveCapacityFailures = 0
    const committed = outcome.committed
    if (current.selected && committed.omittedCount > 0n) {
      callbacks.onOmittedEntries?.(committed.omittedCount)
    }
    yield* scanDiscoveryDirectory(
      catalog,
      selection,
      tracker,
      current,
      committed,
      rootPath,
      visited,
      queues,
      signal,
      callbacks,
    )
  }
  // Only report unmatched explicit targets once the entire reachable catalog
  // traversed cleanly; a skipped or stopped directory may still contain them.
  if (traversalComplete && !signal.aborted && tracker.hasRemainingTargets) {
    callbacks.onUnmatchedTargets?.(tracker.remainingTargets())
  }
}

type DiscoveryLoadOutcome =
  | Readonly<{ kind: 'loaded'; committed: CommittedDir }>
  | Readonly<{ kind: 'skip'; consecutiveCapacityFailures: number }>
  | Readonly<{ kind: 'stop' }>

async function loadDiscoveryDirectory(
  catalog: CatalogClient,
  current: DiscoveryFrame,
  signal: AbortSignal,
  callbacks: DiscoveryCallbacks,
  consecutiveCapacityFailures: number,
): Promise<DiscoveryLoadOutcome> {
  try {
    return { kind: 'loaded', committed: await catalog.loadDirectory(current.id, { signal }) }
  } catch (error) {
    if (signal.aborted) throw error
    callbacks.onDirectoryFailed?.(current.idText, error)
    if (isRelayAccessDenied(error)) throw error
    if (isBrowserCatalogStoreExhausted(error)) return { kind: 'stop' }
    if (catalogCapacityReason(error) === undefined) {
      return { kind: 'skip', consecutiveCapacityFailures }
    }
    const nextCapacityFailures = consecutiveCapacityFailures + 1
    return nextCapacityFailures >= CONSECUTIVE_CAPACITY_FAILURE_LIMIT
      ? { kind: 'stop' }
      : { kind: 'skip', consecutiveCapacityFailures: nextCapacityFailures }
  }
}

async function* scanDiscoveryDirectory(
  catalog: CatalogClient,
  selection: FrozenSelectionPolicy,
  tracker: SelectionDiscoveryTracker,
  current: DiscoveryFrame,
  committed: CommittedDir,
  rootPath: readonly string[],
  visited: Set<string>,
  queues: DiscoveryQueues<DiscoveryFrame>,
  signal: AbortSignal,
  callbacks: DiscoveryCallbacks,
): AsyncGenerator<DiscoveredItem, void> {
  for (let pageIndex = 0; pageIndex < committed.pageCount; pageIndex++) {
    signal.throwIfAborted()
    const page = await catalog.page(committed, pageIndex, signal)
    for (const entry of page.entries) {
      signal.throwIfAborted()
      const emitted = classifyDiscoveryEntry(
        selection,
        tracker,
        current,
        entry,
        rootPath,
        visited,
        queues,
        callbacks,
      )
      if (emitted !== undefined) yield emitted
    }
    if (!current.selected && !tracker.hasRemainingTargets) return
  }
}

function classifyDiscoveryEntry(
  selection: FrozenSelectionPolicy,
  tracker: SelectionDiscoveryTracker,
  current: DiscoveryFrame,
  entry: CatalogEntry,
  rootPath: readonly string[],
  visited: Set<string>,
  queues: DiscoveryQueues<DiscoveryFrame>,
  callbacks: DiscoveryCallbacks,
): DiscoveredItem | undefined {
  tracker.observe(entry)
  const sourcePath = snapshotCatalogPath([...current.path, entry.name])
  const selected = selection.selected(entry, current.ancestry)
  if (entry.kind === 'file') {
    if (!selected) return undefined
    const stripped = stripRootPath(sourcePath, rootPath)
    const relativePath = stripped.length > 0 ? stripped : Object.freeze([entry.name])
    const item: DiscoveredFile = Object.freeze({ kind: 'file', entry, sourcePath, relativePath })
    callbacks.onFileDiscovered?.(item)
    return item
  }
  if (visited.has(entry.idText)) return undefined
  visited.add(entry.idText)
  if (shouldTraverseDirectory(selection, tracker, entry.idText, current.ancestry, selected)) {
    const childAncestry = [...current.ancestry, entry.idText]
    queues.enqueue({
      id: entry.id,
      idText: entry.idText,
      path: sourcePath,
      ancestry: childAncestry,
      selected,
    }, tracker.isHintedDirectory(childAncestry))
  }
  return selected
    ? Object.freeze({
        kind: 'directory',
        entry,
        sourcePath,
        relativePath: stripRootPath(sourcePath, rootPath),
        selected: true,
      })
    : undefined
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
