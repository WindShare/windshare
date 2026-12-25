import {
  CatalogClientError,
  SMALL_DIRECTORY_MAX_PAGES,
  type CatalogClient,
  type CatalogScanOptions,
} from '../catalog/client'
import { extendCatalogPathBytes } from '../catalog/path-policy'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import {
  buildChainFileSourcePath,
  createChildChainNode,
  createRootChainNode,
  directoryChainAncestry,
  directoryChainIdBytes,
  directoryChainSourcePath,
  EMPTY_PATH,
  SelectionDiscoveryTracker,
  shouldTraverseDirectory,
  type DirectoryChainNode,
  type DiscoveryFrame,
} from './discovery-traversal'
import { commonDirectoryAncestor, ProbeFrontier } from './probe-frontier'

export type SelectionShape =
  | Readonly<{ kind: 'empty' }>
  | Readonly<{
      kind: 'single-file'
      file: Extract<CatalogEntry, { kind: 'file' }>
      sourcePath: readonly string[]
      exactBytes: bigint
    }>
  | Readonly<{
      kind: 'tree'
      suggestedName: string
      /**
       * Source catalog path prefix anchored as the result root (e.g. `['Photos']`
       * or `['Photos', 'Trip']`), or `[]` for a synthetic multi-root wrapper.
       */
      rootPath: readonly string[]
      knownFileCount: number
      knownDirectoryCount: number
      /** UTF-8 bytes of selected paths including the result root name, without directory suffixes. */
      knownPathBytes: number
      knownBytes: bigint
      complete: boolean
    }>

const DEFAULT_ARCHIVE_NAME = 'windshare-download'
// Small flat directories (up to SMALL_DIRECTORY_MAX_PAGES / 1,024 entries,
// ~1 pipelined round-trip past page 0) finish probing so Quick ZIP and upfront
// size/quota warnings stay accurate and cacheSmallDirectory warms the browse
// cache in lockstep; wider directories settle on page 0 so offer planning stays 1-RTT.
export const SHAPE_EXACT_FLAT_PAGE_LIMIT = SMALL_DIRECTORY_MAX_PAGES

export type ShapeProbeCatalog = Pick<CatalogClient, 'scanDirectoryUnordered'>

interface ActiveDirectory extends DiscoveryFrame {
  readonly ancestry: readonly string[]
}

interface ProbeState {
  singleFile: Extract<CatalogEntry, { kind: 'file' }> | undefined
  selectedFiles: number
  selectedDirectories: number
  sourcePathBytes: number
  knownBytes: bigint
  commonRoot: DirectoryChainNode | undefined
  unprobedRoot: DirectoryChainNode | undefined
  failedUnselectedRoot: DirectoryChainNode | undefined
  firstDirectoryError: unknown
  complete: boolean
}

interface ProbeContext {
  readonly catalog: ShapeProbeCatalog
  readonly selection: FrozenSelectionPolicy
  readonly tracker: SelectionDiscoveryTracker
  readonly syntheticRoot: ShareDescriptor['syntheticRoot']
  readonly frontier: ProbeFrontier
  readonly state: ProbeState
  readonly signal: AbortSignal
}

/**
 * Classifies the user's selection (empty / single file / tree) and anchors its
 * result root without descending into already-selected directories. Directory
 * contents and size totals are discovered progressively during transfer.
 */
export async function inspectSelectionShape(
  descriptor: ShareDescriptor,
  catalog: ShapeProbeCatalog,
  selection: FrozenSelectionPolicy,
  signal: AbortSignal,
): Promise<SelectionShape> {
  signal.throwIfAborted()
  const rootSelected = selection.directorySelected(descriptor.syntheticRootId, [])
  const tracker = new SelectionDiscoveryTracker(selection, descriptor.syntheticRootId)
  if (!rootSelected && !tracker.hasRemainingTargets) {
    return Object.freeze({ kind: 'empty' })
  }
  return probeSelectionSubtree(descriptor, catalog, selection, tracker, rootSelected, signal)
}

async function probeSelectionSubtree(
  descriptor: ShareDescriptor,
  catalog: ShapeProbeCatalog,
  selection: FrozenSelectionPolicy,
  tracker: SelectionDiscoveryTracker,
  rootSelected: boolean,
  signal: AbortSignal,
): Promise<SelectionShape> {
  const ctx: ProbeContext = {
    catalog,
    selection,
    tracker,
    syntheticRoot: descriptor.syntheticRoot,
    frontier: new ProbeFrontier(),
    state: {
      singleFile: undefined,
      selectedFiles: 0,
      selectedDirectories: 0,
      sourcePathBytes: 0,
      knownBytes: 0n,
      commonRoot: undefined,
      unprobedRoot: undefined,
      failedUnselectedRoot: undefined,
      firstDirectoryError: undefined,
      complete: true,
    },
    signal,
  }
  const root = createRootChainNode(descriptor.syntheticRootId)
  ctx.frontier.schedule(root, rootSelected, tracker.isHintedDirectory([root.idText]))
  while (true) {
    signal.throwIfAborted()
    const next = ctx.frontier.next(tracker)
    if (next.kind === 'done') break
    if (next.kind === 'incomplete') {
      ctx.state.complete = false
      ctx.state.unprobedRoot = commonDirectoryAncestor(ctx.state.unprobedRoot, next.root)
      break
    }
    const ancestry = directoryChainAncestry(next.frame.node)
    await probeDirectoryPages(ctx, { ...next.frame, ancestry }, next.guided)
  }

  if (ctx.state.selectedFiles === 0 && ctx.state.selectedDirectories === 0 && ctx.state.firstDirectoryError !== undefined) {
    throw ctx.state.firstDirectoryError
  }
  if (tracker.hasRemainingTargets && ctx.state.failedUnselectedRoot !== undefined) {
    ctx.state.complete = false
    ctx.state.unprobedRoot = commonDirectoryAncestor(ctx.state.unprobedRoot, ctx.state.failedUnselectedRoot)
  }

  return buildProbeShape(ctx.state)
}

function recordProbeDirectoryError(
  ctx: ProbeContext,
  frame: DiscoveryFrame,
  afterFirstPage: boolean,
  error: unknown,
): void {
  if (ctx.signal.aborted || isRelayAccessDenied(error) || error instanceof CatalogClientError) throw error
  // Tolerate per-directory failures while probing so one unreadable subtree
  // cannot block healthy selected siblings; TransferJob reports the failure.
  ctx.state.firstDirectoryError ??= error
  if (afterFirstPage) {
    ctx.state.complete = false
    if (frame.selected) {
      ctx.state.unprobedRoot = commonDirectoryAncestor(ctx.state.unprobedRoot, frame.node)
    }
  }
  if (!frame.selected) {
    ctx.state.failedUnselectedRoot = commonDirectoryAncestor(ctx.state.failedUnselectedRoot, frame.node)
  }
}

async function probeDirectoryPages(ctx: ProbeContext, dir: ActiveDirectory, guided: boolean): Promise<void> {
  const queuedGuidedChildren = new Set<string>()
  const scannedPages = dir.resume?.scannedPages ?? new Set<number>()
  if (
    dir.resume !== undefined &&
    shouldStopAfterScan(ctx, dir, guided, scannedPages, dir.resume.pageCount, queuedGuidedChildren)
  ) {
    return
  }
  try {
    await ctx.catalog.scanDirectoryUnordered(
      directoryChainIdBytes(dir.node, ctx.syntheticRoot),
      page => {
        if (scannedPages.has(page.pageIndex)) return 'continue'
        scannedPages.add(page.pageIndex)
        recordProbedPageEntries(ctx, dir, page, queuedGuidedChildren)
        const stop = shouldStopAfterScan(
          ctx,
          dir,
          guided,
          scannedPages,
          page.pageCount,
          queuedGuidedChildren,
        )
        return stop ? 'stop' : 'continue'
      },
      probeScanOptions(dir, ctx.signal),
    )
  } catch (error) {
    recordProbeDirectoryError(ctx, dir, scannedPages.size > 0, error)
  }
}

// Opt selected flat roots into small-directory browse-cache retention so
// immediately following downloads, pagination, and offer refreshes stay 0 RTT
// for small roots, while wide roots and unselected ancestor/fallback searches
// remain strictly non-polluting.
function probeScanOptions(dir: DiscoveryFrame, signal: AbortSignal): CatalogScanOptions {
  if (dir.selected && dir.node.depth === 0) {
    return { signal, cacheSmallDirectory: true }
  }
  return { signal }
}

function shouldStopAfterScan(
  ctx: ProbeContext,
  dir: ActiveDirectory,
  guided: boolean,
  scannedPages: Set<number>,
  pageCount: number,
  queuedGuidedChildren: ReadonlySet<string>,
): boolean {
  if (!dir.selected && !ctx.tracker.hasRemainingTargets) return true
  if (canSettleMultiPageTreeProbe(dir, scannedPages.size < pageCount, pageCount, ctx.tracker, ctx.state)) {
    ctx.state.complete = false
    return true
  }
  // Deferring uncached tail pages of a wide guided parent avoids fetching dozens
  // of never-loaded pages before descending into the hinted child (orthogonal to
  // browse cache retention, which only protects already-loaded pages).
  if (guided && ctx.tracker.canDeferDirectoryScan(dir.ancestry, queuedGuidedChildren)) {
    ctx.frontier.defer(dir, scannedPages, pageCount)
    return true
  }
  return false
}

function recordProbedPageEntries(
  ctx: ProbeContext,
  dir: ActiveDirectory,
  page: CatalogPage,
  queuedGuidedChildren: Set<string>,
): void {
  for (const entry of page.entries) {
    recordProbedEntry(ctx, dir, entry, queuedGuidedChildren)
  }
}

// Once the tree root covers this directory and no targets remain, later pages
// cannot change the shape. Only small flat roots still need exact ZIP totals.
function canSettleMultiPageTreeProbe(
  dir: DiscoveryFrame,
  hasUnscannedPages: boolean,
  pageCount: number,
  tracker: SelectionDiscoveryTracker,
  state: ProbeState,
): boolean {
  return (
    hasUnscannedPages &&
    dir.selected &&
    !tracker.hasRemainingTargets &&
    (state.selectedDirectories > 0 || (pageCount > SHAPE_EXACT_FLAT_PAGE_LIMIT && state.selectedFiles > 1)) &&
    state.commonRoot !== undefined &&
    commonDirectoryAncestor(state.commonRoot, dir.node) === state.commonRoot
  )
}

function recordProbedEntry(
  ctx: ProbeContext,
  dir: ActiveDirectory,
  entry: CatalogEntry,
  queuedGuidedChildren: Set<string>,
): void {
  ctx.tracker.observe(entry)
  const selected = ctx.selection.selected(entry, dir.ancestry)
  if (entry.kind === 'file') {
    // Every entry must still satisfy the path policy, including unselected
    // siblings. Only a confirmed single-file offer needs the full file path.
    const pathBytes = extendCatalogPathBytes(dir.node.depth, dir.node.pathBytes, entry.name)
    if (!selected) return
    ctx.state.selectedFiles += 1
    ctx.state.sourcePathBytes += pathBytes
    ctx.state.knownBytes += entry.expectedSize
    ctx.state.commonRoot = commonDirectoryAncestor(ctx.state.commonRoot, dir.node)
    ctx.state.singleFile = ctx.state.selectedFiles === 1 && ctx.state.selectedDirectories === 0
      ? entry
      : undefined
    return
  }
  const node = createChildChainNode(dir.node, entry.idText, entry.name)
  if (selected) {
    ctx.state.selectedDirectories += 1
    ctx.state.sourcePathBytes += node.pathBytes
    ctx.state.singleFile = undefined
    ctx.state.complete = false
    ctx.state.commonRoot = commonDirectoryAncestor(ctx.state.commonRoot, node)
  }
  const hinted = ctx.tracker.isHintedChildDirectory(dir.ancestry, entry.idText)
  // Selecting a folder settles the tree without opening its contents, unless
  // a nested explicit override still needs verification.
  if (selected && !hinted) return
  if (!shouldTraverseDirectory(ctx.selection, ctx.tracker, entry.idText, dir.ancestry, selected)) return
  if (ctx.frontier.schedule(node, selected, hinted) && hinted) queuedGuidedChildren.add(entry.idText)
}

function buildProbeShape(state: ProbeState): SelectionShape {
  if (state.selectedFiles === 0 && state.selectedDirectories === 0 && state.complete) {
    return Object.freeze({ kind: 'empty' })
  }
  if (state.complete && state.singleFile !== undefined && state.commonRoot !== undefined) {
    return Object.freeze({
      kind: 'single-file',
      file: state.singleFile,
      sourcePath: buildChainFileSourcePath(state.commonRoot, state.singleFile.name),
      exactBytes: state.singleFile.expectedSize,
    })
  }
  const root = state.commonRoot && commonDirectoryAncestor(state.unprobedRoot, state.commonRoot)
  const rootPath = root === undefined ? EMPTY_PATH : directoryChainSourcePath(root)
  // The common root can move up on later pages. Strip its parents and separator
  // once from the aggregate so probing never needs to retain individual paths.
  const prefixBytes = root?.parent?.pathBytes ?? 0
  const omittedBytes = prefixBytes === 0 ? 0 : (prefixBytes + 1) * (state.selectedFiles + state.selectedDirectories)
  return Object.freeze({
    kind: 'tree',
    suggestedName: rootPath.at(-1) ?? DEFAULT_ARCHIVE_NAME,
    rootPath,
    knownFileCount: state.selectedFiles,
    knownDirectoryCount: state.selectedDirectories,
    knownPathBytes: state.sourcePathBytes - omittedBytes,
    knownBytes: state.knownBytes,
    complete: state.complete,
  })
}
