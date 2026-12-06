import { CatalogClientError, type CatalogClient } from '../catalog/client'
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
// Retry a shape probe at most once when a directory switches generation mid-scan
// (e.g., cached browse pages superseded by a fresher generation), preventing
// cross-generation splicing without looping indefinitely on oscillating senders.
const SHAPE_GENERATION_CHANGE_RETRIES = 1

type ShapeProbeCatalog =
  Pick<CatalogClient, 'browsePage'> &
  Partial<Pick<CatalogClient, 'peekCachedPages' | 'scanDirectory' | 'touchCachedPage'>>

interface DirectoryScanProgress {
  readonly scannedPages: Set<number>
  readonly pageCount: number
  readonly generationText: string
}

interface ProbeFrame extends TraversableFrame {
  readonly firstPage?: CatalogPage
  readonly resume?: DirectoryScanProgress
}

class ProbeGenerationChangedError extends Error {
  constructor() {
    super('Catalog directory generation changed while probing selection shape')
    this.name = 'ProbeGenerationChangedError'
  }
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
  readonly useCachedPages: boolean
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
  for (let attempt = 0; ; attempt += 1) {
    try {
      return await inspectSelectionShapeAttempt(
        descriptor,
        catalog,
        selection,
        rootSelected,
        attempt === 0,
        signal,
      )
    } catch (error) {
      if (!(error instanceof ProbeGenerationChangedError)) throw error
      if (attempt >= SHAPE_GENERATION_CHANGE_RETRIES) {
        throw new CatalogClientError(
          'Catalog directory generation did not stabilize while probing selection shape',
          { cause: error },
        )
      }
    }
  }
}

async function inspectSelectionShapeAttempt(
  descriptor: ShareDescriptor,
  catalog: ShapeProbeCatalog,
  selection: FrozenSelectionPolicy,
  rootSelected: boolean,
  useCachedPages: boolean,
  signal: AbortSignal,
): Promise<SelectionShape> {
  signal.throwIfAborted()
  const tracker = new SelectionDiscoveryTracker(selection, descriptor.syntheticRootId)
  if (!rootSelected && !tracker.hasRemainingTargets) {
    return Object.freeze({ kind: 'empty' })
  }

  // When the root itself is unselected, let probeSelectionSubtree check verified
  // cached pages first so selecting items on a later page of a wide root never
  // re-fetches an evicted page 0 or thrashes the browse LRU.
  const cachedRootPages = useCachedPages && !rootSelected
    ? catalog.peekCachedPages?.(descriptor.syntheticRoot)
    : undefined
  if (cachedRootPages !== undefined && cachedRootPages.length > 0) {
    const cachedPage0 = cachedRootPages.find(page => page.pageIndex === 0)
    return probeSelectionSubtree(descriptor, catalog, selection, tracker, rootSelected, cachedPage0, useCachedPages, signal)
  }

  const rootFirstPage = await catalog.browsePage(descriptor.syntheticRoot, 0, { signal })
  if (rootFirstPage.pageCount === 1 && rootFirstPage.entries.length === 0) {
    return Object.freeze({ kind: 'empty' })
  }

  const rootAncestry = [descriptor.syntheticRootId]
  // Fast path: sole root file selected (multi-page roots always contain >= 2 entries).
  if (rootFirstPage.pageCount === 1 && rootFirstPage.entries.length === 1) {
    const sole = rootFirstPage.entries[0]
    if (sole?.kind === 'file') {
      if (!selection.selected(sole, rootAncestry)) return Object.freeze({ kind: 'empty' })
      return Object.freeze({
        kind: 'single-file',
        file: sole,
        sourcePath: Object.freeze([sole.name]),
        exactBytes: sole.expectedSize,
      })
    }
  }

  return probeSelectionSubtree(descriptor, catalog, selection, tracker, rootSelected, rootFirstPage, useCachedPages, signal)
}

async function probeSelectionSubtree(
  descriptor: ShareDescriptor,
  catalog: ShapeProbeCatalog,
  selection: FrozenSelectionPolicy,
  tracker: SelectionDiscoveryTracker,
  rootSelected: boolean,
  rootFirstPage: CatalogPage | undefined,
  useCachedPages: boolean,
  signal: AbortSignal,
): Promise<SelectionShape> {
  const ctx: ProbeContext = {
    catalog,
    selection,
    tracker,
    useCachedPages,
    visited: new Set<string>([descriptor.syntheticRootId]),
    queues: new DiscoveryQueues<ProbeFrame>(),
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
    ...(rootFirstPage === undefined ? {} : { firstPage: rootFirstPage }),
  }
  ctx.queues.enqueue(rootFrame, tracker.isHintedDirectory(rootFrame.ancestry))

  const budget: ProbeBudget = { fallbackScanned: 0, guidedScanned: 0 }
  while (true) {
    signal.throwIfAborted()
    const next = ctx.queues.next(tracker)
    if (next === undefined) break
    // A selected directory enqueued only for a hinted descendant becomes redundant
    // once that hint is satisfied elsewhere; never load its contents unless it is
    // resuming an already-opened scan.
    if (next.frame.selected && next.frame.firstPage === undefined && next.frame.resume === undefined && !next.guided) {
      continue
    }
    if (!admitProbeDirectory(next.guided, budget)) {
      ctx.state.complete = false
      ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, next.frame.path)
      ctx.queues.forEachPendingPath(tracker, path => {
        ctx.state.unprobedRoot = mergePathPrefix(ctx.state.unprobedRoot, path)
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

async function loadProbePage(
  ctx: ProbeContext,
  frame: ProbeFrame,
  pageIndex: number,
): Promise<CatalogPage | undefined> {
  if (pageIndex === 0 && frame.firstPage !== undefined) return frame.firstPage
  try {
    return await ctx.catalog.browsePage(frame.id, pageIndex, { signal: ctx.signal })
  } catch (error) {
    recordProbeDirectoryError(ctx, frame, pageIndex > 0, error)
    return undefined
  }
}

function recordProbeDirectoryError(
  ctx: ProbeContext,
  frame: ProbeFrame,
  afterFirstPage: boolean,
  error: unknown,
): void {
  if (ctx.signal.aborted || isRelayAccessDenied(error)) throw error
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
  const initialScan = dir.resume ?? (
    ctx.useCachedPages && !dir.selected && ctx.tracker.hasRemainingTargets
      ? probeCachedDirectoryPages(ctx, dir, guided, queuedGuidedChildren)
      : undefined
  )
  const scannedPages = initialScan?.scannedPages ?? new Set<number>()
  const activeGeneration = initialScan?.generationText
  const pageCount = initialScan?.pageCount ?? 1
  if (
    initialScan !== undefined &&
    shouldStopAfterScan(ctx, dir, guided, scannedPages, pageCount, activeGeneration, queuedGuidedChildren)
  ) {
    return
  }
  if (ctx.catalog.scanDirectory !== undefined) {
    await scanUncachedDirectoryPages(ctx, dir, guided, scannedPages, activeGeneration, queuedGuidedChildren)
    return
  }
  await browseUncachedDirectoryPages(ctx, dir, guided, scannedPages, activeGeneration, pageCount, queuedGuidedChildren)
}

async function scanUncachedDirectoryPages(
  ctx: ProbeContext,
  dir: ProbeFrame,
  guided: boolean,
  scannedPages: Set<number>,
  initialGeneration: string | undefined,
  queuedGuidedChildren: Set<string>,
): Promise<void> {
  let activeGeneration = initialGeneration
  let generationChanged = false
  let pagesSeen = 0
  try {
    await ctx.catalog.scanDirectory!(
      dir.id,
      page => {
        pagesSeen += 1
        if (activeGeneration !== undefined && page.generationText !== activeGeneration) {
          generationChanged = true
          // Retain the fresher page 0 so the generation-change retry reuses it
          // in 0 RTT and clears stale cached pages from the superseded generation.
          return page.pageIndex === 0 ? 'retain-and-stop' : 'stop'
        }
        activeGeneration = page.generationText
        if (scannedPages.has(page.pageIndex)) return 'continue'
        scannedPages.add(page.pageIndex)
        const matched = recordProbedPageEntries(ctx, dir, page, queuedGuidedChildren)
        const stop = shouldStopAfterScan(
          ctx,
          dir,
          guided,
          scannedPages,
          page.pageCount,
          activeGeneration,
          queuedGuidedChildren,
        )
        if (matched) return stop ? 'retain-and-stop' : 'retain-and-continue'
        return stop ? 'stop' : 'continue'
      },
      {
        signal: ctx.signal,
        useCachedPages: ctx.useCachedPages,
        ...(dir.firstPage === undefined ? {} : { firstPage: dir.firstPage }),
      },
    )
  } catch (error) {
    recordProbeDirectoryError(ctx, dir, pagesSeen > 0, error)
    return
  }
  if (generationChanged) {
    throw new ProbeGenerationChangedError()
  }
}

async function browseUncachedDirectoryPages(
  ctx: ProbeContext,
  dir: ProbeFrame,
  guided: boolean,
  scannedPages: Set<number>,
  initialGeneration: string | undefined,
  initialPageCount: number,
  queuedGuidedChildren: Set<string>,
): Promise<void> {
  let activeGeneration = initialGeneration
  let pageCount = initialPageCount
  for (let pageIndex = 0; pageIndex < pageCount; pageIndex += 1) {
    ctx.signal.throwIfAborted()
    if (scannedPages.has(pageIndex)) continue
    const page = await loadProbePage(ctx, dir, pageIndex)
    if (page === undefined) return
    activeGeneration = requireConsistentProbeGeneration(activeGeneration, page)
    pageCount = page.pageCount
    scannedPages.add(pageIndex)
    recordProbedPageEntries(ctx, dir, page, queuedGuidedChildren)
    if (shouldStopAfterScan(ctx, dir, guided, scannedPages, pageCount, activeGeneration, queuedGuidedChildren)) {
      return
    }
  }
}

function shouldStopAfterScan(
  ctx: ProbeContext,
  dir: ProbeFrame,
  guided: boolean,
  scannedPages: Set<number>,
  pageCount: number,
  activeGeneration: string | undefined,
  queuedGuidedChildren: ReadonlySet<string>,
): boolean {
  if (!dir.selected && !ctx.tracker.hasRemainingTargets) return true
  if (canSettleMultiPageTreeProbe(dir, scannedPages.size < pageCount, ctx.tracker, ctx.state)) {
    ctx.state.complete = false
    return true
  }
  if (
    guided &&
    activeGeneration !== undefined &&
    ctx.tracker.canDeferDirectoryScan(dir.ancestry, queuedGuidedChildren)
  ) {
    deferRemainingProbePages(dir, scannedPages, pageCount, activeGeneration, ctx.queues)
    return true
  }
  return false
}

function deferRemainingProbePages(
  dir: ProbeFrame,
  scannedPages: Set<number>,
  pageCount: number,
  generationText: string,
  queues: DiscoveryQueues<ProbeFrame>,
): void {
  if (scannedPages.size >= pageCount) return
  const deferred: ProbeFrame = {
    id: dir.id,
    idText: dir.idText,
    path: dir.path,
    ancestry: dir.ancestry,
    selected: dir.selected,
    resume: { scannedPages, pageCount, generationText },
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

function requireConsistentProbeGeneration(
  activeGeneration: string | undefined,
  page: CatalogPage,
): string {
  if (activeGeneration !== undefined && page.generationText !== activeGeneration) {
    throw new ProbeGenerationChangedError()
  }
  return page.generationText
}

function recordProbedPageEntries(
  ctx: ProbeContext,
  dir: ProbeFrame,
  page: CatalogPage,
  queuedGuidedChildren: Set<string>,
): boolean {
  let matched = false
  for (const entry of page.entries) {
    if (recordProbedEntry(ctx, dir, entry, queuedGuidedChildren)) {
      matched = true
    }
  }
  return matched
}

function probeCachedDirectoryPages(
  ctx: ProbeContext,
  dir: ProbeFrame,
  guided: boolean,
  queuedGuidedChildren: Set<string>,
): DirectoryScanProgress | undefined {
  const cached = ctx.catalog.peekCachedPages?.(dir.id)
  if (cached === undefined || cached.length === 0) return undefined
  const expectedGeneration = dir.firstPage?.generationText ?? cached[0]!.generationText
  const candidates = dir.firstPage === undefined ? cached : [dir.firstPage, ...cached]
  const scannedPages = new Set<number>()
  let pageCount = dir.firstPage?.pageCount ?? 1
  for (const page of candidates) {
    requireConsistentProbeGeneration(expectedGeneration, page)
    if (scannedPages.has(page.pageIndex)) continue
    pageCount = page.pageCount
    scannedPages.add(page.pageIndex)
    if (recordProbedPageEntries(ctx, dir, page, queuedGuidedChildren)) {
      ctx.catalog.touchCachedPage?.(dir.id, page.pageIndex)
    }
    if (
      !ctx.tracker.hasRemainingTargets ||
      (guided && ctx.tracker.canDeferDirectoryScan(dir.ancestry, queuedGuidedChildren))
    ) {
      break
    }
  }
  return scannedPages.size > 0
    ? { scannedPages, pageCount, generationText: expectedGeneration }
    : undefined
}

// Once a selected multi-page directory has already confirmed a tree shape
// (a selected subdirectory or at least two selected files) anchored at or
// above dir.path with no unmatched explicit targets remaining, later pages
// cannot alter shape classification or rootPath; settle immediately in 1 RTT
// and leave full enumeration and totals to progressive transfer discovery.
function canSettleMultiPageTreeProbe(
  dir: ProbeFrame,
  hasUnscannedPages: boolean,
  tracker: SelectionDiscoveryTracker,
  state: ProbeState,
): boolean {
  return (
    hasUnscannedPages &&
    dir.selected &&
    !tracker.hasRemainingTargets &&
    (state.selectedDirectories > 0 || state.selectedFiles > 1) &&
    state.commonRoot !== undefined &&
    isSegmentPrefix(state.commonRoot, dir.path)
  )
}

function recordProbedEntry(
  ctx: ProbeContext,
  dir: ProbeFrame,
  entry: CatalogEntry,
  queuedGuidedChildren: Set<string>,
): boolean {
  ctx.tracker.observe(entry)
  const entryPath = snapshotCatalogPath([...dir.path, entry.name])
  const selected = ctx.selection.selected(entry, dir.ancestry)
  if (entry.kind === 'file') {
    if (!selected) return false
    ctx.state.selectedFiles += 1
    ctx.state.knownBytes += entry.expectedSize
    extendCommonRoot(ctx.state, dir.path)
    ctx.state.singleFile = ctx.state.selectedFiles === 1 && ctx.state.selectedDirectories === 0
      ? { file: entry, sourcePath: entryPath }
      : undefined
    return true
  }
  if (selected) {
    ctx.state.selectedDirectories += 1
    ctx.state.singleFile = undefined
    ctx.state.complete = false
    extendCommonRoot(ctx.state, entryPath)
  }
  if (ctx.visited.has(entry.idText) || dir.ancestry.includes(entry.idText)) return selected
  ctx.visited.add(entry.idText)
  const childAncestry = [...dir.ancestry, entry.idText]
  const hinted = ctx.tracker.isHintedDirectory(childAncestry)
  // A selected directory already settles the shape as a tree anchored at or above
  // its own path; only descend into it if a hinted descendant target must be matched
  // to avoid fallback scans across unselected siblings.
  if (selected && !hinted) return true
  if (!selected && !shouldTraverseDirectory(ctx.selection, ctx.tracker, entry.idText, dir.ancestry, false)) return false
  if (hinted) queuedGuidedChildren.add(entry.idText)
  ctx.queues.enqueue({
    id: entry.id,
    idText: entry.idText,
    path: entryPath,
    ancestry: childAncestry,
    selected,
  }, hinted)
  return selected || hinted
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
