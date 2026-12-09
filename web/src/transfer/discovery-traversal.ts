import {
  CATALOG_PATH_DEPTH,
  extendCatalogPathBytes,
  snapshotCatalogPath,
} from '../catalog/path-policy'
import type { CatalogEntry } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { decodeBase64Url, encodeBase64Url } from '../crypto/bytes'

export const EMPTY_PATH: readonly string[] = Object.freeze([])

/**
 * Compact parent-linked directory chain avoiding per-sibling `path` and
 * `ancestry` array copies while waiting in discovery fallback stacks.
 */
export interface DirectoryChainNode {
  readonly parent: DirectoryChainNode | null
  readonly idText: string
  readonly name: string
  readonly depth: number
  readonly pathBytes: number
}

export function createRootChainNode(syntheticRootId: string): DirectoryChainNode {
  return {
    parent: null,
    idText: syntheticRootId,
    name: '',
    depth: 0,
    pathBytes: 0,
  }
}

export function createChildChainNode(
  parent: DirectoryChainNode,
  idText: string,
  name: string,
): DirectoryChainNode {
  const pathBytes = extendCatalogPathBytes(parent.depth, parent.pathBytes, name)
  return {
    parent,
    idText,
    name,
    depth: parent.depth + 1,
    pathBytes,
  }
}

export function directoryChainAncestry(node: DirectoryChainNode): readonly string[] {
  const ancestry = new Array<string>(node.depth + 1)
  let cursor: DirectoryChainNode | null = node
  while (cursor !== null) {
    ancestry[cursor.depth] = cursor.idText
    cursor = cursor.parent
  }
  return ancestry
}

export function directoryChainSourcePath(node: DirectoryChainNode): readonly string[] {
  if (node.depth === 0) return EMPTY_PATH
  const segments = new Array<string>(node.depth)
  let cursor: DirectoryChainNode | null = node
  while (cursor !== null && cursor.depth > 0) {
    segments[cursor.depth - 1] = cursor.name
    cursor = cursor.parent
  }
  return snapshotCatalogPath(segments)
}

export function buildChainFileSourcePath(
  parent: DirectoryChainNode,
  fileName: string,
): readonly string[] {
  extendCatalogPathBytes(parent.depth, parent.pathBytes, fileName)
  const segments = new Array<string>(parent.depth + 1)
  segments[parent.depth] = fileName
  let cursor: DirectoryChainNode | null = parent
  while (cursor !== null && cursor.depth > 0) {
    segments[cursor.depth - 1] = cursor.name
    cursor = cursor.parent
  }
  return snapshotCatalogPath(segments)
}

export function directoryChainIdBytes(
  node: DirectoryChainNode,
  syntheticRoot: Uint8Array<ArrayBuffer>,
): Uint8Array<ArrayBuffer> {
  if (node.depth === 0) return syntheticRoot
  const decoded = decodeBase64Url(node.idText)
  if (decoded === undefined) {
    throw new TypeError('Discovery directory node carries an invalid identity')
  }
  return decoded
}

export function isValidDiscoveryPathHint(sourcePath: readonly string[]): boolean {
  if (sourcePath.length === 0 || sourcePath.length > CATALOG_PATH_DEPTH) return false
  let pathBytes = 0
  for (let index = 0; index < sourcePath.length; index += 1) {
    try {
      pathBytes = extendCatalogPathBytes(index, pathBytes, sourcePath[index]!)
    } catch {
      return false
    }
  }
  return true
}

export function stripDiscoveryRootPath(
  sourcePath: readonly string[],
  rootPath: readonly string[],
): readonly string[] {
  if (rootPath.length === 0 || sourcePath.length < rootPath.length) return sourcePath
  for (let index = 0; index < rootPath.length; index += 1) {
    if (sourcePath[index] !== rootPath[index]) return sourcePath
  }
  return Object.freeze(sourcePath.slice(rootPath.length))
}

export interface MissingSelectionTarget {
  readonly kind: 'directory' | 'file'
  readonly idText: string
}

export interface TraversableFrame {
  readonly id: Uint8Array
  readonly idText: string
  readonly path: readonly string[]
  readonly ancestry: readonly string[]
  readonly selected: boolean
}

export interface DeferredDirectoryScan {
  readonly scannedPages: Set<number>
  readonly pageCount: number
}

interface PositiveTarget {
  readonly kind: 'directory' | 'file'
  readonly parentAncestry: readonly string[] | undefined
}

/**
 * Tracks unmatched positive (`selected: true`) overrides across authenticated pages.
 * Catalog node IDs are unique within a share, so once every positive override is
 * observed, no unselected directory can contain another selected node. Draft
 * ancestry paths act only as search-priority hints; every traversed edge is still
 * verified against authenticated pages and fallback directories remain eligible
 * while any target is unmatched.
 */
export class SelectionDiscoveryTracker {
  readonly #remaining = new Map<string, PositiveTarget>()

  constructor(selection: FrozenSelectionPolicy, syntheticRootId: string) {
    const hints = buildParentAncestryHints(selection, syntheticRootId)
    for (const rule of selection.canonicalRules) {
      if (!rule.selected) continue
      const idText = encodeBase64Url(rule.id)
      // Discovery always begins at the synthetic root itself.
      if (rule.kind === 'directory' && idText === syntheticRootId) continue
      this.#remaining.set(idText, {
        kind: rule.kind,
        parentAncestry: hints.get(ruleHintKey(rule.kind, idText)),
      })
    }
  }

  get hasRemainingTargets(): boolean {
    return this.#remaining.size > 0
  }

  /**
   * Returns true when every unmatched positive override carries a draft
   * parent-ancestry hint so guided scans can defer unhinted sibling folders
   * unless a hint proves stale.
   */
  get allRemainingTargetsHinted(): boolean {
    if (this.#remaining.size === 0) return false
    for (const target of this.#remaining.values()) {
      if (target.parentAncestry === undefined) return false
    }
    return true
  }

  hasTarget(kind: 'directory' | 'file', idText: string): boolean {
    const target = this.#remaining.get(idText)
    return target !== undefined && target.kind === kind
  }

  remainingTargets(): readonly MissingSelectionTarget[] {
    return Object.freeze(
      [...this.#remaining.entries()]
        .map(([idText, target]): MissingSelectionTarget => Object.freeze({ kind: target.kind, idText }))
        .sort((left, right) => left.kind.localeCompare(right.kind) || left.idText.localeCompare(right.idText)),
    )
  }

  observe(entry: CatalogEntry): void {
    const target = this.#remaining.get(entry.idText)
    if (target !== undefined && target.kind === entry.kind) {
      this.#remaining.delete(entry.idText)
    }
  }

  isHintedDirectory(directoryAncestry: readonly string[]): boolean {
    for (const target of this.#remaining.values()) {
      if (target.parentAncestry !== undefined && isSegmentPrefix(directoryAncestry, target.parentAncestry)) {
        return true
      }
    }
    return false
  }

  isHintedChildDirectory(parentAncestry: readonly string[], childIdText: string): boolean {
    const childDepth = parentAncestry.length
    for (const target of this.#remaining.values()) {
      const hint = target.parentAncestry
      if (
        hint !== undefined &&
        hint.length > childDepth &&
        hint[childDepth] === childIdText &&
        isSegmentPrefix(parentAncestry, hint)
      ) {
        return true
      }
    }
    return false
  }

  /**
   * Returns true once every unmatched positive target either points outside this
   * directory's hinted branch or already has its hinted direct child directory
   * queued for guided exploration, allowing remaining uncached pages to defer
   * behind `#guided` without pruning stale-hint fallbacks.
   */
  canDeferDirectoryScan(
    directoryAncestry: readonly string[],
    queuedGuidedChildren: ReadonlySet<string>,
  ): boolean {
    if (this.#remaining.size === 0) return false
    for (const target of this.#remaining.values()) {
      const hint = target.parentAncestry
      if (hint === undefined) return false
      if (!isSegmentPrefix(directoryAncestry, hint)) continue
      if (hint.length === directoryAncestry.length) return false
      const nextChildId = hint[directoryAncestry.length]
      if (nextChildId === undefined || !queuedGuidedChildren.has(nextChildId)) {
        return false
      }
    }
    return true
  }
}

export interface QueueableDiscoveryFrame {
  readonly selected: boolean
}

export interface DiscoveryQueuesOptions<T extends QueueableDiscoveryFrame> {
  readonly fallbackOrder?: 'fifo' | 'lifo'
  readonly ancestryOf: (frame: T) => readonly string[]
}

const FIFO_COMPACT_HEAD_THRESHOLD = 64

class FifoQueue<T> {
  #items: T[] = []
  #head = 0

  get length(): number {
    return this.#items.length - this.#head
  }

  push(item: T): void {
    this.#items.push(item)
  }

  shift(): T | undefined {
    if (this.#head >= this.#items.length) return undefined
    const item = this.#items[this.#head]!
    this.#head += 1
    if (this.#head >= FIFO_COMPACT_HEAD_THRESHOLD && this.#head * 2 >= this.#items.length) {
      this.#items = this.#items.slice(this.#head)
      this.#head = 0
    }
    return item
  }

  clear(): void {
    this.#items.length = 0
    this.#head = 0
  }

  forEach(visit: (item: T) => void): void {
    for (let index = this.#head; index < this.#items.length; index += 1) {
      visit(this.#items[index]!)
    }
  }
}

export class DiscoveryQueues<T extends QueueableDiscoveryFrame> {
  readonly #fallbackOrder: 'fifo' | 'lifo'
  readonly #ancestryOf: (frame: T) => readonly string[]
  readonly #guided: T[] = []
  readonly #selected = new FifoQueue<T>()
  readonly #fallbackFifo = new FifoQueue<T>()
  readonly #fallbackStack: T[] = []

  constructor(options: DiscoveryQueuesOptions<T>) {
    this.#fallbackOrder = options.fallbackOrder ?? 'fifo'
    this.#ancestryOf = options.ancestryOf
  }

  enqueue(frame: T, hinted: boolean): void {
    if (hinted) {
      this.#guided.push(frame)
    } else if (frame.selected) {
      this.#selected.push(frame)
    } else {
      this.#pushFallback(frame)
    }
  }

  /**
   * Queues a directory's fallback children in canonical visit order while
   * keeping LIFO DFS stacks bounded to active tree depth rather than full width.
   */
  enqueueFallbackBatch(frames: readonly T[]): void {
    if (this.#fallbackOrder === 'lifo') {
      for (let index = frames.length - 1; index >= 0; index -= 1) {
        this.#fallbackStack.push(frames[index]!)
      }
      return
    }
    for (const frame of frames) {
      this.#fallbackFifo.push(frame)
    }
  }

  /**
   * Queues an incomplete directory scan strictly behind guided and selected work
   * so it only resumes if hints fail to resolve every positive target.
   */
  deferFallback(frame: T): void {
    this.#pushFallback(frame)
  }

  next(tracker: SelectionDiscoveryTracker): { readonly frame: T; readonly guided: boolean } | undefined {
    const guided = this.#nextGuided(tracker)
    if (guided !== undefined) return { frame: guided, guided: true }
    const selected = this.#selected.shift()
    if (selected !== undefined) return { frame: selected, guided: false }
    if (!tracker.hasRemainingTargets) {
      this.#clearFallback()
      return undefined
    }
    const fallback = this.#popFallback()
    if (fallback !== undefined) return { frame: fallback, guided: false }
    return undefined
  }

  forEachPendingFrame(
    tracker: SelectionDiscoveryTracker,
    visit: (frame: T) => void,
  ): void {
    for (const frame of this.#guided) {
      if (frame.selected || tracker.hasRemainingTargets) visit(frame)
    }
    this.#selected.forEach(visit)
    if (tracker.hasRemainingTargets) {
      if (this.#fallbackOrder === 'lifo') {
        for (const frame of this.#fallbackStack) visit(frame)
      } else {
        this.#fallbackFifo.forEach(visit)
      }
    }
  }

  #pushFallback(frame: T): void {
    if (this.#fallbackOrder === 'lifo') {
      this.#fallbackStack.push(frame)
    } else {
      this.#fallbackFifo.push(frame)
    }
  }

  #popFallback(): T | undefined {
    return this.#fallbackOrder === 'lifo'
      ? this.#fallbackStack.pop()
      : this.#fallbackFifo.shift()
  }

  #clearFallback(): void {
    this.#fallbackStack.length = 0
    this.#fallbackFifo.clear()
  }

  #nextGuided(tracker: SelectionDiscoveryTracker): T | undefined {
    while (this.#guided.length > 0) {
      const frame = this.#guided.pop()!
      if (tracker.isHintedDirectory(this.#ancestryOf(frame))) return frame
      if (frame.selected) {
        this.#selected.push(frame)
      } else if (tracker.hasRemainingTargets) {
        this.#pushFallback(frame)
      }
    }
    return undefined
  }
}

export function isSegmentPrefix(prefix: readonly string[], full: readonly string[]): boolean {
  if (prefix.length > full.length) return false
  for (let index = 0; index < prefix.length; index++) {
    if (prefix[index] !== full[index]) return false
  }
  return true
}

export function shouldTraverseDirectory(
  selection: FrozenSelectionPolicy,
  tracker: SelectionDiscoveryTracker,
  directoryId: string,
  parentAncestry: readonly string[],
  selected: boolean,
): boolean {
  if (selected) return true
  return tracker.hasRemainingTargets && selection.shouldDiscover(directoryId, parentAncestry)
}

function ruleHintKey(kind: 'directory' | 'file', idText: string): string {
  return `${kind}:${idText}`
}

function buildParentAncestryHints(
  selection: FrozenSelectionPolicy,
  syntheticRootId: string,
): Map<string, readonly string[]> {
  const hints = new Map<string, readonly string[]>()
  if (selection.draftRules === undefined) return hints
  for (const rule of selection.draftRules) {
    if (!rule.selected) continue
    const idText = encodeBase64Url(rule.id)
    const parentAncestry = normalizeParentAncestry(rule.kind, idText, rule.ancestry, syntheticRootId)
    if (parentAncestry !== undefined) {
      hints.set(ruleHintKey(rule.kind, idText), parentAncestry)
    }
  }
  return hints
}

function normalizeParentAncestry(
  kind: 'directory' | 'file',
  idText: string,
  ancestry: readonly string[],
  syntheticRootId: string,
): readonly string[] | undefined {
  if (ancestry.length === 0 || ancestry[0] !== syntheticRootId) return undefined
  if (kind === 'file') return ancestry
  if (ancestry.length < 2 || ancestry.at(-1) !== idText) return undefined
  return ancestry.slice(0, -1)
}
