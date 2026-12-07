import type { CatalogEntry } from '../catalog/records'
import type { FrozenSelectionPolicy } from '../catalog/selection'
import { encodeBase64Url } from '../crypto/bytes'

export const EMPTY_PATH: readonly string[] = Object.freeze([])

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
  readonly #positiveFileIds = new Set<string>()

  constructor(selection: FrozenSelectionPolicy, syntheticRootId: string) {
    const hints = buildParentAncestryHints(selection, syntheticRootId)
    for (const rule of selection.canonicalRules) {
      if (!rule.selected) continue
      const idText = encodeBase64Url(rule.id)
      // Discovery always begins at the synthetic root itself.
      if (rule.kind === 'directory' && idText === syntheticRootId) continue
      if (rule.kind === 'file') this.#positiveFileIds.add(idText)
      this.#remaining.set(idText, {
        kind: rule.kind,
        parentAncestry: hints.get(ruleHintKey(rule.kind, idText)),
      })
    }
  }

  get hasRemainingTargets(): boolean {
    return this.#remaining.size > 0
  }

  isPositiveFileTarget(idText: string): boolean {
    return this.#positiveFileIds.has(idText)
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

export class DiscoveryQueues<T extends TraversableFrame> {
  readonly #guided: T[] = []
  readonly #selected: T[] = []
  readonly #fallback: T[] = []

  enqueue(frame: T, hinted: boolean): void {
    if (hinted) {
      this.#guided.push(frame)
    } else if (frame.selected) {
      this.#selected.push(frame)
    } else {
      this.#fallback.push(frame)
    }
  }

  /**
   * Queues an incomplete directory scan strictly behind guided and selected work
   * so it only resumes if hints fail to resolve every positive target.
   */
  deferFallback(frame: T): void {
    this.#fallback.push(frame)
  }

  next(tracker: SelectionDiscoveryTracker): { readonly frame: T; readonly guided: boolean } | undefined {
    const guided = this.#nextGuided(tracker)
    if (guided !== undefined) return { frame: guided, guided: true }
    if (this.#selected.length > 0) {
      return { frame: this.#selected.shift()!, guided: false }
    }
    if (!tracker.hasRemainingTargets) {
      this.#fallback.length = 0
      return undefined
    }
    if (this.#fallback.length > 0) {
      return { frame: this.#fallback.shift()!, guided: false }
    }
    return undefined
  }

  forEachPendingPath(
    tracker: SelectionDiscoveryTracker,
    visit: (path: readonly string[]) => void,
  ): void {
    for (const frame of this.#guided) {
      if (frame.selected || tracker.hasRemainingTargets) visit(frame.path)
    }
    for (const frame of this.#selected) visit(frame.path)
    if (tracker.hasRemainingTargets) {
      for (const frame of this.#fallback) visit(frame.path)
    }
  }

  #nextGuided(tracker: SelectionDiscoveryTracker): T | undefined {
    while (this.#guided.length > 0) {
      const frame = this.#guided.pop()!
      if (tracker.isHintedDirectory(frame.ancestry)) return frame
      if (frame.selected) {
        this.#selected.push(frame)
      } else if (tracker.hasRemainingTargets) {
        this.#fallback.push(frame)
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
