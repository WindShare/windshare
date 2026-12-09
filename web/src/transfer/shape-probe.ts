import {
  CatalogClientError,
  SMALL_DIRECTORY_MAX_PAGES,
  type CatalogClient,
  type CatalogScanOptions,
} from '../catalog/client'
import { CATALOG_PATH_DEPTH, snapshotCatalogPath } from '../catalog/path-policy'
import type { CatalogEntry, CatalogPage, ShareDescriptor } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { isRelayAccessDenied } from '../receiver/recovery-failure'
import {
  DiscoveryQueues,
  EMPTY_PATH,
  SelectionDiscoveryTracker,
  isSegmentPrefix,
  shouldTraverseDirectory,
  type DeferredDirectoryScan,
  type TraversableFrame,
} from './discovery-traversal'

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
      knownBytes: bigint
      complete: boolean
    }>

const DEFAULT_ARCHIVE_NAME = 'windshare-download'
// Bound unhinted fallback directory reads when locating explicit targets without
// valid ancestry hints, so offer probing never scans an entire share upfront.
const SHAPE_FALLBACK_DIRECTORY_LIMIT = 4
// Bound guided ancestor verification to the maximum legal catalog depth plus root
// so deep explicitly selected targets still resolve without allowing unbounded walks.
const SHAPE_GUIDED_DIRECTORY_LIMIT = CATALOG_PATH_DEPTH + 1
// Small flat directories (up to SMALL_DIRECTORY_MAX_PAGES / 1,024 entries,
// ~1 pipelined round-trip past page 0) finish probing so Quick ZIP and upfront
// size/quota warnings stay accurate and cacheSmallDirectory warms the browse
// cache in lockstep; wider directories settle on page 0 so offer planning stays 1-RTT.
export const SHAPE_EXACT_FLAT_PAGE_LIMIT = SMALL_DIRECTORY_MAX_PAGES

export type ShapeProbeCatalog = Pick<CatalogClient, 'scanDirectoryUnordered'>

interface ProbeFrame extends TraversableFrame {
  readonly resume?: DeferredDirectoryScan
}

interface ProbeState {
  singleFile: { file: Extract<CatalogEntry, { kind: 'file' }>; sourcePath: readonly string[] } | undefined
  selectedFiles: number
  selectedDirectories: number
  knownBytes: bigint
  commonRoot: readonly string[] | undefined
  unprobedRoot: readonly string[] | undefined
  failedUnselectedRoot: readonly string[] | undefined
  firstDirectoryError: unknown
  complete: boolean
}

interface ProbeBudget {
  fallbackScanned: number
  guidedScanned: number
}

interface ProbeContext {
  readonly catalog: ShapeProbeCatalog
  readonly selection: FrozenSelectionPolicy
  readonly tracker: SelectionDiscoveryTracker
  readonly visited: Set<string>
  readonly queues: DiscoveryQueues<ProbeFrame>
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
    visited: new Set<string>([descriptor.syntheticRootId]),
    queues: new DiscoveryQueues<ProbeFrame>({ ancestryOf: frame => frame.ancestry }),
    state: {
      singleFile: undefined,
      selectedFiles: 0,
      selectedDirectories: 0,
      knownBytes: 0n,
      commonRoot: undefined,
      unprobedRoot: undefined,
      failedUnselectedRoot: undefined,
      firstDirectoryError: undefined,
      complete: true,
    },
    signal,
  }
  const rootFrame: ProbeFrame = {
    id: descriptor.syntheticRoot,
    idText: descriptor.syntheticRootId,
    path: EMPTY_PATH,
    ancestry: [descriptor.syntheticRootId],
    selected: rootSelected,
  }
  ctx.queues.enqueue(rootFrame, tracker.isHintedDirectory(rootFrame.ancestry))

  const budget: ProbeBudget = { fallbackScanned: 0, guidedScanned: 0 }
  while (true) {
    signal.throwIfAborted()
    const next = ctx.queues.next(tracker)
    if (next === undefined) break
    // A selected non-root directory enqueued only for a hinted descendant becomes
    // redundant once that hint is satisfied elsewhere; never scan its contents
    // unless it is resuming an already-opened scan.
    if (
      next.frame.selected &&
      next.frame.ancestry.length > 1 &&
      next.frame.resume === undefined &&
      !next.guided
    ) {
      continue
    }
    // A deferred directory already paid its admission budget on initial entry;
    // resuming its remaining pages continues that scan without double-charging fallbackScanned.
    if (next.frame.resume === undefined && !admitProbeDirectory(next.guided, budget)) {
      ctx.state.complete = false
      ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, next.frame.path)
      ctx.queues.forEachPendingFrame(tracker, frame => {
        ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, frame.path)
      })
      break
    }
    await probeDirectoryPages(ctx, next.frame, next.guided)
  }

  if (ctx.state.selectedFiles === 0 && ctx.state.selectedDirectories === 0 && ctx.state.firstDirectoryError !== undefined) {
    throw ctx.state.firstDirectoryError
  }
  if (tracker.hasRemainingTargets && ctx.state.failedUnselectedRoot !== undefined) {
    ctx.state.complete = false
    ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, ctx.state.failedUnselectedRoot)
  }

  return buildProbeShape(ctx.state)
}

function admitProbeDirectory(guided: boolean, budget: ProbeBudget): boolean {
  if (guided && budget.guidedScanned < SHAPE_GUIDED_DIRECTORY_LIMIT) {
    budget.guidedScanned += 1
    return true
  }
  if (budget.fallbackScanned >= SHAPE_FALLBACK_DIRECTORY_LIMIT) return false
  budget.fallbackScanned += 1
  return true
}

function recordProbeDirectoryError(
  ctx: ProbeContext,
  frame: ProbeFrame,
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
      ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, frame.path)
    }
  }
  if (!frame.selected) {
    ctx.state.failedUnselectedRoot = mergePathPrefix(ctx.state.failedUnselectedRoot, frame.path)
  }
}

async function probeDirectoryPages(ctx: ProbeContext, dir: ProbeFrame, guided: boolean): Promise<void> {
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
      dir.id,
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
function probeScanOptions(dir: ProbeFrame, signal: AbortSignal): CatalogScanOptions {
  if (dir.selected && dir.ancestry.length === 1) {
    return { signal, cacheSmallDirectory: true }
  }
  return { signal }
}

function shouldStopAfterScan(
  ctx: ProbeContext,
  dir: ProbeFrame,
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
    deferRemainingProbePages(dir, scannedPages, pageCount, ctx.queues)
    return true
  }
  return false
}

function deferRemainingProbePages(
  dir: ProbeFrame,
  scannedPages: Set<number>,
  pageCount: number,
  queues: DiscoveryQueues<ProbeFrame>,
): void {
  if (scannedPages.size >= pageCount) return
  const deferred: ProbeFrame = {
    id: dir.id,
    idText: dir.idText,
    path: dir.path,
    ancestry: dir.ancestry,
    selected: dir.selected,
    resume: { scannedPages, pageCount },
  }
  // A selected synthetic root may still need its remaining pages for
  // single-file-vs-tree disambiguation after guided targets resolve; all other
  // directories only need their remaining pages as a stale-hint fallback.
  if (dir.selected && dir.ancestry.length === 1) {
    queues.enqueue(deferred, false)
  } else {
    queues.deferFallback(deferred)
  }
}

function recordProbedPageEntries(
  ctx: ProbeContext,
  dir: ProbeFrame,
  page: CatalogPage,
  queuedGuidedChildren: Set<string>,
): void {
  for (const entry of page.entries) {
    recordProbedEntry(ctx, dir, entry, queuedGuidedChildren)
  }
}

// Once a selected multi-page directory has already confirmed a tree shape
// anchored at or above dir.path with no unmatched explicit targets remaining,
// later pages cannot alter shape classification or rootPath:
// - any selected subdirectory already makes the subtree incomplete, so settle immediately;
// - flat multi-file roots beyond SHAPE_EXACT_FLAT_PAGE_LIMIT settle on page 0 in 1 RTT,
//   while 2–4 page flat roots finish probing so Quick ZIP and size/quota checks stay exact.
function canSettleMultiPageTreeProbe(
  dir: ProbeFrame,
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
    isSegmentPrefix(state.commonRoot, dir.path)
  )
}

function recordProbedEntry(
  ctx: ProbeContext,
  dir: ProbeFrame,
  entry: CatalogEntry,
  queuedGuidedChildren: Set<string>,
): void {
  ctx.tracker.observe(entry)
  const entryPath = snapshotCatalogPath([...dir.path, entry.name])
  const selected = ctx.selection.selected(entry, dir.ancestry)
  if (entry.kind === 'file') {
    if (!selected) return
    ctx.state.selectedFiles += 1
    ctx.state.knownBytes += entry.expectedSize
    extendCommonRoot(ctx.state, dir.path)
    ctx.state.singleFile = ctx.state.selectedFiles === 1 && ctx.state.selectedDirectories === 0
      ? { file: entry, sourcePath: entryPath }
      : undefined
    return
  }
  if (selected) {
    ctx.state.selectedDirectories += 1
    ctx.state.singleFile = undefined
    ctx.state.complete = false
    extendCommonRoot(ctx.state, entryPath)
  }
  if (ctx.visited.has(entry.idText) || dir.ancestry.includes(entry.idText)) return
  ctx.visited.add(entry.idText)
  const childAncestry = [...dir.ancestry, entry.idText]
  const hinted = ctx.tracker.isHintedDirectory(childAncestry)
  // A selected directory already settles the shape as a tree anchored at or above
  // its own path; only descend into it if a hinted descendant target must be matched
  // to avoid fallback scans across unselected siblings.
  if (selected && !hinted) return
  if (!selected && !shouldTraverseDirectory(ctx.selection, ctx.tracker, entry.idText, dir.ancestry, false)) return
  if (hinted) queuedGuidedChildren.add(entry.idText)
  ctx.queues.enqueue({
    id: entry.id,
    idText: entry.idText,
    path: entryPath,
    ancestry: childAncestry,
    selected,
  }, hinted)
}

function buildProbeShape(state: ProbeState): SelectionShape {
  if (state.selectedFiles === 0 && state.selectedDirectories === 0 && state.complete) {
    return Object.freeze({ kind: 'empty' })
  }
  if (state.complete && state.singleFile !== undefined && state.selectedFiles === 1 && state.selectedDirectories === 0) {
    return Object.freeze({
      kind: 'single-file',
      file: state.singleFile.file,
      sourcePath: state.singleFile.sourcePath,
      exactBytes: state.singleFile.file.expectedSize,
    })
  }
  const rootPath = resolveProbeRootPath(state)
  return Object.freeze({
    kind: 'tree',
    suggestedName: rootPath.at(-1) ?? DEFAULT_ARCHIVE_NAME,
    rootPath,
    knownFileCount: state.selectedFiles,
    knownBytes: state.knownBytes,
    complete: state.complete,
  })
}

function mergePathPrefix(
  current: readonly string[] | undefined,
  next: readonly string[],
): readonly string[] {
  return current === undefined ? next : commonPathPrefix(current, next)
}

function extendCommonRoot(state: ProbeState, directoryPath: readonly string[]): void {
  state.commonRoot = mergePathPrefix(state.commonRoot, directoryPath)
}

function commonPathPrefix(
  left: readonly string[],
  right: readonly string[],
): readonly string[] {
  const limit = Math.min(left.length, right.length)
  let matched = 0
  while (matched < limit && left[matched] === right[matched]) matched += 1
  if (matched === left.length) return left
  if (matched === right.length) return right
  return Object.freeze(left.slice(0, matched))
}

function resolveProbeRootPath(state: ProbeState): readonly string[] {
  let root = state.commonRoot
  if (root === undefined) return EMPTY_PATH
  if (state.unprobedRoot !== undefined) {
    root = commonPathPrefix(root, state.unprobedRoot)
  }
  return root.length === 0 ? EMPTY_PATH : root
}
