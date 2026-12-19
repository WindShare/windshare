import { CATALOG_PATH_DEPTH } from '../catalog/path-policy'
import {
  DiscoveryQueues,
  type DirectoryChainNode,
  type DiscoveryFrame,
  type SelectionDiscoveryTracker,
} from './discovery-traversal'

// A single hinted target can require every legal ancestor plus the synthetic root.
// Searching outside those hints must never turn offer planning into a full traversal.
const GUIDED_DIRECTORY_LIMIT = CATALOG_PATH_DEPTH + 1
const FALLBACK_DIRECTORY_LIMIT = 4

type ProbeStep =
  | { readonly kind: 'scan'; readonly frame: DiscoveryFrame; readonly guided: boolean }
  | { readonly kind: 'incomplete'; readonly root: DirectoryChainNode }
  | { readonly kind: 'done' }

/** Each scheduled directory has one chain node, also shared by its resumed pages. */
export function commonDirectoryAncestor(
  left: DirectoryChainNode | undefined,
  right: DirectoryChainNode,
): DirectoryChainNode {
  if (left === undefined) return right
  let a = left
  let b = right
  while (a.depth > b.depth) a = a.parent!
  while (b.depth > a.depth) b = b.parent!
  while (a !== b) {
    a = a.parent!
    b = b.parent!
  }
  return a
}

export class ProbeFrontier {
  readonly #queues = new DiscoveryQueues('fifo')
  readonly #scheduled = new Set<string>()
  #guidedScanned = 0
  #fallbackScanned = 0
  #fallbackQueued = 0
  #overflowRoot: DirectoryChainNode | undefined

  schedule(node: DirectoryChainNode, selected: boolean, hinted: boolean): boolean {
    if (this.#scheduled.has(node.idText)) return false
    if (!selected && !hinted && !this.#reserveFallback(node)) return false
    this.#scheduled.add(node.idText)
    this.#queues.enqueue({ node, selected }, hinted)
    return true
  }

  #reserveFallback(node: DirectoryChainNode): boolean {
    if (this.#fallbackQueued < FALLBACK_DIRECTORY_LIMIT) {
      this.#fallbackQueued += 1
      return true
    }
    // FIFO guarantees the first excess directory can never be opened. Keep its
    // position so a later page continuation cannot jump the cutoff. All further
    // siblings need only contribute to the root if targets are still unresolved.
    const firstOverflow = this.#overflowRoot === undefined
    this.#overflowRoot = commonDirectoryAncestor(this.#overflowRoot, node)
    return firstOverflow
  }

  defer(frame: DiscoveryFrame, scannedPages: Set<number>, pageCount: number): void {
    if (scannedPages.size >= pageCount) return
    const deferred = { node: frame.node, selected: frame.selected, resume: { scannedPages, pageCount } }
    // Only the selected synthetic root can still change single-file vs tree
    // after all explicit targets match. Other tails only serve stale hints.
    if (frame.selected && frame.node.depth === 0) this.#queues.enqueue(deferred, false)
    else this.#queues.deferFallback(deferred)
  }

  next(tracker: SelectionDiscoveryTracker): ProbeStep {
    while (true) {
      const next = this.#queues.next(tracker)
      if (next === undefined) return { kind: 'done' }
      const { frame, guided } = next
      // Continuations already paid admission. A selected folder whose hint
      // resolved elsewhere already established the tree without a content scan.
      if (frame.resume === undefined) {
        if (frame.selected && frame.node.depth > 0 && !guided) continue
        if (!this.#admit(guided)) {
          return { kind: 'incomplete', root: this.#pendingRoot(frame.node, tracker) }
        }
      }
      return { kind: 'scan', frame, guided }
    }
  }

  #admit(guided: boolean): boolean {
    if (guided && this.#guidedScanned < GUIDED_DIRECTORY_LIMIT) {
      this.#guidedScanned += 1
      return true
    }
    if (this.#fallbackScanned >= FALLBACK_DIRECTORY_LIMIT) return false
    this.#fallbackScanned += 1
    return true
  }

  #pendingRoot(node: DirectoryChainNode, tracker: SelectionDiscoveryTracker): DirectoryChainNode {
    let root = tracker.hasRemainingTargets ? commonDirectoryAncestor(this.#overflowRoot, node) : node
    this.#queues.forEachPendingFrame(tracker, frame => {
      root = commonDirectoryAncestor(root, frame.node)
    })
    return root
  }
}
