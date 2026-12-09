import {
  CatalogClientError,
  type CatalogDiscoveryEntryMatch,
  type CatalogDiscoverySession,
} from '../catalog/client'
import type { CatalogEntry } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import {
  buildChainFileSourcePath,
  createChildChainNode,
  directoryChainSourcePath,
  isValidDiscoveryPathHint,
  type DirectoryChainNode,
  type SelectionDiscoveryTracker,
} from './discovery-traversal'
import type { DiscoveryPathHint } from './selection'

export interface PathHintResolutionHooks<TItem> {
  readonly syntheticRoot: Uint8Array<ArrayBuffer>
  readonly selection: FrozenSelectionPolicy
  readonly tracker: SelectionDiscoveryTracker
  readonly visitedDirectories: Set<string>
  readonly emittedSelectedNodes: Set<string>
  readonly signal: AbortSignal
  readonly enqueueSelectedDirectory: (node: DirectoryChainNode) => void
  readonly makeFileItem: (
    entry: Extract<CatalogEntry, { kind: 'file' }>,
    sourcePath: readonly string[],
  ) => TItem
  readonly makeDirectoryItem: (
    entry: Extract<CatalogEntry, { kind: 'directory' }>,
    sourcePath: readonly string[],
  ) => TItem
  readonly emitItem: (item: TItem) => Generator<TItem, void>
  readonly onDirectoryFailure: (directoryIdText: string, error: unknown) => 'continue' | 'stop'
}

interface VerifiedPathHintStep {
  readonly parentDirIdText: string
  readonly match: CatalogDiscoveryEntryMatch
  readonly childNode: DirectoryChainNode | undefined
}

type PathHintWalkResult =
  | Readonly<{ kind: 'miss' }>
  | Readonly<{ kind: 'fatal'; directoryIdText: string; error: unknown }>
  | Readonly<{ kind: 'matched'; steps: readonly VerifiedPathHintStep[]; parentNode: DirectoryChainNode }>

/**
 * Speculatively resolves non-authoritative single-file or single-folder source
 * paths via `session.findEntry` before falling back to full tree traversal.
 * Claims are committed only after every segment and the leaf identity match,
 * leaving zero unrelated sibling state on cold catalogs or stale hints.
 */
export async function* resolveDiscoveryPathHints<TItem>(
  session: CatalogDiscoverySession,
  hooks: PathHintResolutionHooks<TItem>,
  rootNode: DirectoryChainNode,
  pathHints: readonly DiscoveryPathHint[],
): AsyncGenerator<TItem, 'continue' | 'stop'> {
  const claimedParents = new Set<string>()
  for (const hint of pathHints) {
    hooks.signal.throwIfAborted()
    if (!hooks.tracker.hasTarget(hint.kind, hint.idText)) continue
    const outcome = yield* tryResolveSinglePathHint(session, hooks, rootNode, hint, claimedParents)
    if (outcome === 'stop') {
      releaseClaimedParents(session, claimedParents)
      return 'stop'
    }
  }
  if (!hooks.tracker.hasRemainingTargets) {
    releaseClaimedParents(session, claimedParents)
  }
  return 'continue'
}

async function* tryResolveSinglePathHint<TItem>(
  session: CatalogDiscoverySession,
  hooks: PathHintResolutionHooks<TItem>,
  rootNode: DirectoryChainNode,
  hint: DiscoveryPathHint,
  claimedParents: Set<string>,
): AsyncGenerator<TItem, 'continue' | 'stop'> {
  if (!isValidDiscoveryPathHint(hint.sourcePath)) return 'continue'
  const walked = await walkPathHintChain(session, hooks, rootNode, hint)
  if (walked.kind === 'miss') return 'continue'
  if (walked.kind === 'fatal') {
    return hooks.onDirectoryFailure(walked.directoryIdText, walked.error)
  }
  return yield* commitVerifiedPathHint(hooks, walked.steps, walked.parentNode, claimedParents)
}

async function walkPathHintChain<TItem>(
  session: CatalogDiscoverySession,
  hooks: PathHintResolutionHooks<TItem>,
  rootNode: DirectoryChainNode,
  hint: DiscoveryPathHint,
): Promise<PathHintWalkResult> {
  const steps: VerifiedPathHintStep[] = []
  let currentNode = rootNode
  let currentId: Uint8Array = hooks.syntheticRoot
  const ancestry: string[] = [rootNode.idText]

  for (let index = 0; index < hint.sourcePath.length; index += 1) {
    hooks.signal.throwIfAborted()
    const lookup = await lookupHintSegment(session, hooks.signal, currentNode, currentId, hint.sourcePath[index]!)
    if (lookup.kind !== 'found') return lookup
    const isLeaf = index === hint.sourcePath.length - 1
    if (isLeaf) {
      return finalizeLeafHintStep(hooks.selection, currentNode, ancestry, hint, lookup.match, steps)
    }
    const next = advanceIntermediateHintStep(hooks.selection, currentNode, ancestry, lookup.match, steps)
    if (next === undefined) return { kind: 'miss' }
    currentNode = next.node
    currentId = next.id
  }
  return { kind: 'miss' }
}

async function lookupHintSegment(
  session: CatalogDiscoverySession,
  signal: AbortSignal,
  currentNode: DirectoryChainNode,
  currentId: Uint8Array,
  segment: string,
): Promise<
  | Readonly<{ kind: 'found'; match: CatalogDiscoveryEntryMatch }>
  | Readonly<{ kind: 'miss' }>
  | Readonly<{ kind: 'fatal'; directoryIdText: string; error: unknown }>
> {
  try {
    const match = await session.findEntry(currentId, segment, { signal })
    return match === undefined ? { kind: 'miss' } : { kind: 'found', match }
  } catch (error) {
    if (signal.aborted || isRelayAccessDenied(error) || error instanceof CatalogClientError) {
      return { kind: 'fatal', directoryIdText: currentNode.idText, error }
    }
    // Non-terminal directory lookup errors fall back to regular discovery so
    // standard failure reporting and sibling fallback stay authoritative.
    return { kind: 'miss' }
  }
}

function advanceIntermediateHintStep(
  selection: FrozenSelectionPolicy,
  currentNode: DirectoryChainNode,
  ancestry: string[],
  match: CatalogDiscoveryEntryMatch,
  steps: VerifiedPathHintStep[],
): { readonly node: DirectoryChainNode; readonly id: Uint8Array } | undefined {
  const { entry } = match
  if (entry.kind !== 'directory' || ancestry.includes(entry.idText)) return undefined
  if (selection.directorySelected(entry.idText, ancestry)) return undefined
  const childNode = createChildChainNode(currentNode, entry.idText, entry.name)
  steps.push({ parentDirIdText: currentNode.idText, match, childNode })
  ancestry.push(entry.idText)
  return { node: childNode, id: entry.id }
}

function finalizeLeafHintStep(
  selection: FrozenSelectionPolicy,
  parentNode: DirectoryChainNode,
  ancestry: readonly string[],
  hint: DiscoveryPathHint,
  match: CatalogDiscoveryEntryMatch,
  steps: VerifiedPathHintStep[],
): PathHintWalkResult {
  const { entry } = match
  if (entry.kind !== hint.kind || entry.idText !== hint.idText) return { kind: 'miss' }
  if (!selection.selected(entry, ancestry)) return { kind: 'miss' }
  const childNode = entry.kind === 'directory'
    ? createChildChainNode(parentNode, entry.idText, entry.name)
    : undefined
  steps.push({ parentDirIdText: parentNode.idText, match, childNode })
  return { kind: 'matched', steps, parentNode }
}

async function* commitVerifiedPathHint<TItem>(
  hooks: PathHintResolutionHooks<TItem>,
  steps: readonly VerifiedPathHintStep[],
  parentNode: DirectoryChainNode,
  claimedParents: Set<string>,
): AsyncGenerator<TItem, 'continue' | 'stop'> {
  // Commit ownership only after every segment and the leaf identity match,
  // leaving zero unrelated claims behind when a persisted hint is stale.
  // Do not mark intermediate unselected ancestors in `visitedDirectories`:
  // `findEntry` only resolved one child edge, so if another positive target
  // remains unmatched, fallback discovery must still be allowed to scan them.
  for (const step of steps) {
    try {
      await step.match.claim(hooks.signal)
    } catch (error) {
      return hooks.onDirectoryFailure(step.parentDirIdText, error)
    }
    claimedParents.add(step.parentDirIdText)
  }

  const leafStep = steps.at(-1)!
  const leafEntry = leafStep.match.entry
  hooks.tracker.observe(leafEntry)
  hooks.emittedSelectedNodes.add(leafEntry.idText)
  if (leafEntry.kind === 'file') {
    const sourcePath = buildChainFileSourcePath(parentNode, leafEntry.name)
    yield* hooks.emitItem(hooks.makeFileItem(leafEntry, sourcePath))
    return 'continue'
  }
  const leafNode = leafStep.childNode!
  hooks.visitedDirectories.add(leafEntry.idText)
  const sourcePath = directoryChainSourcePath(leafNode)
  hooks.enqueueSelectedDirectory(leafNode)
  yield* hooks.emitItem(hooks.makeDirectoryItem(leafEntry, sourcePath))
  return 'continue'
}

function releaseClaimedParents(
  session: CatalogDiscoverySession,
  parents: ReadonlySet<string>,
): void {
  for (const dirIdText of parents) {
    session.completeDirectoryScan(dirIdText)
  }
}
