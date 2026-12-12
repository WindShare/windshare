import { DEFAULT_MAX_DISCOVERY_CLAIMED_NODES } from '../catalog/directory-scan'
import { CATALOG_PATH_DEPTH } from '../catalog/path-policy'
import { CATALOG_IDENTITY_BYTES } from '../catalog/records'
import { frozenSelectionPolicy, type FrozenSelectionPolicy } from '../catalog/selection'
import { decodeBase64Url, encodeBase64Url } from '../crypto/bytes'

export interface DiscoveryPathHint {
  readonly kind: 'directory' | 'file'
  readonly idText: string
  readonly sourcePath: readonly string[]
}

export type ArtifactKind = 'original-file' | 'directory-tree' | 'zip-archive'

export interface SelectionRuleRecord {
  readonly kind: 'directory' | 'file'
  readonly id: string
  readonly selected: boolean
}

/** Plain-JSON selection specification persisted directly in IndexedDB without binary codecs. */
export interface SelectionSpec {
  readonly shareInstance: string
  readonly syntheticRoot: string
  readonly defaultSelected: boolean
  readonly rules: readonly SelectionRuleRecord[]
  /** Optional child-to-parent links for discovery only, excluded from task identity. */
  readonly parentIdHints?: Readonly<Record<string, string>>
}

export interface ResolvedArtifactSpec {
  readonly kind: ArtifactKind
  readonly name: string
  /**
   * Source catalog path prefix anchored as the result root.
   * Discovery strips this prefix to produce paths relative to the artifact root.
   */
  readonly rootPath?: readonly string[]
  /** Set for single-file downloads so single-file layouts avoid an extra wrapper folder. */
  readonly singleFileId?: string
  readonly singleFilePath?: readonly string[]
  readonly singleFileSize?: bigint
}

const TASK_ID_BYTES = 16
const EMPTY_ROOT_PATH: readonly string[] = Object.freeze([])

export function artifactRootPath(artifact: ResolvedArtifactSpec): readonly string[] {
  if (artifact.rootPath !== undefined) return artifact.rootPath
  if (artifact.singleFilePath !== undefined && artifact.singleFilePath.length > 1) {
    return Object.freeze(artifact.singleFilePath.slice(0, -1))
  }
  return EMPTY_ROOT_PATH
}

/**
 * Derives non-authoritative source-path hints for single-file or single-folder
 * selections from persisted artifact metadata so cold resumes resolve in
 * O(depth) lookups instead of blind sibling traversal.
 */
export function discoveryPathHintsForArtifact(
  selection: FrozenSelectionPolicy,
  artifact: ResolvedArtifactSpec,
): readonly DiscoveryPathHint[] {
  if (selection.defaultSelected) return EMPTY_PATH_HINTS
  const positive = selection.canonicalRules.filter(rule => rule.selected)
  if (positive.length !== 1) return EMPTY_PATH_HINTS
  const target = positive[0]!
  const idText = encodeBase64Url(target.id)
  if (target.kind === 'file') {
    if (
      artifact.singleFilePath === undefined ||
      artifact.singleFilePath.length === 0 ||
      (artifact.singleFileId !== undefined && artifact.singleFileId !== idText)
    ) {
      return EMPTY_PATH_HINTS
    }
    return Object.freeze([Object.freeze({
      kind: 'file' as const,
      idText,
      sourcePath: Object.freeze([...artifact.singleFilePath]),
    })])
  }
  if (artifact.rootPath === undefined || artifact.rootPath.length === 0) {
    return EMPTY_PATH_HINTS
  }
  return Object.freeze([Object.freeze({
    kind: 'directory' as const,
    idText,
    sourcePath: Object.freeze([...artifact.rootPath]),
  })])
}

const EMPTY_PATH_HINTS: readonly DiscoveryPathHint[] = Object.freeze([])

export function createTaskId(): string {
  const bytes = new Uint8Array(TASK_ID_BYTES)
  crypto.getRandomValues(bytes)
  if (bytes.every(byte => byte === 0)) bytes[0] = 1
  return encodeBase64Url(bytes)
}

export function selectionSpecFromPolicy(
  shareInstance: string,
  syntheticRoot: string,
  policy: FrozenSelectionPolicy,
): SelectionSpec {
  const rules = policy.canonicalRules
    .map((rule): SelectionRuleRecord => Object.freeze({
      kind: rule.kind,
      id: encodeBase64Url(rule.id),
      selected: rule.selected,
    }))
    .sort((left, right) => left.id.localeCompare(right.id) || left.kind.localeCompare(right.kind))
  return Object.freeze({
    shareInstance,
    syntheticRoot,
    defaultSelected: policy.defaultSelected,
    rules: Object.freeze(rules),
  })
}

/**
 * Only resumable tasks need this index. Shared ancestors cost one link each,
 * even for thousands of siblings selected on different pages.
 */
export function selectionForResume(spec: SelectionSpec, policy: FrozenSelectionPolicy): SelectionSpec {
  // A single positive rule already has the artifact's source-path lookup.
  if (spec.rules.length < 2) return spec
  const targets = spec.rules.filter(rule => rule.selected)
  if (targets.length < 2) return spec
  const parents = new Map<string, string>()
  for (const target of targets) {
    const ancestry = policy.parentAncestryHint(target.id)
    if (ancestry?.[0] !== spec.syntheticRoot) continue
    let child = target.id
    for (let depth = ancestry.length - 1; depth >= 0; depth--) {
      // Catalog IDs have one parent per share. A known edge already leads to the root.
      if (parents.has(child)) break
      if (parents.size >= DEFAULT_MAX_DISCOVERY_CLAIMED_NODES) return spec
      const parent = ancestry[depth]!
      parents.set(child, parent)
      child = parent
    }
  }
  if (parents.size === 0) return spec
  return Object.freeze({ ...spec, parentIdHints: Object.freeze(Object.fromEntries(parents)) })
}

function restoreParentAncestry(
  spec: SelectionSpec, targetId: string, validIds: Set<string>,
): readonly string[] | undefined {
  const parents = spec.parentIdHints
  if (parents == null || typeof parents !== 'object' || targetId === spec.syntheticRoot) return undefined
  const ancestry = new Set<string>()
  let child = targetId
  // A cycle, disconnected chain or malformed link must not invalidate a resumable selection.
  while (ancestry.size < CATALOG_PATH_DEPTH && Object.hasOwn(parents, child)) {
    const parent = parents[child]
    if (typeof parent !== 'string' || parent === targetId || ancestry.has(parent)) return undefined
    if (!validIds.has(parent)) {
      if (parent.length !== targetId.length || validIds.size >= DEFAULT_MAX_DISCOVERY_CLAIMED_NODES) return undefined
      const id = decodeBase64Url(parent)
      if (id?.length !== CATALOG_IDENTITY_BYTES || id.every(byte => byte === 0)) return undefined
      validIds.add(parent)
    }
    ancestry.add(parent)
    if (parent === spec.syntheticRoot) return [...ancestry].reverse()
    child = parent
  }
  return undefined
}

export function policyFromSelectionSpec(spec: SelectionSpec): FrozenSelectionPolicy {
  const validIds = new Set<string>()
  const rules = spec.rules.map(rule => {
    const id = decodeBase64Url(rule.id)
    if (id === undefined) throw new TypeError('Invalid selection rule identity')
    const parentAncestry = rule.selected ? restoreParentAncestry(spec, rule.id, validIds) : undefined
    return {
      kind: rule.kind, id, selected: rule.selected,
      ...(parentAncestry === undefined ? {} : { parentAncestry }),
    }
  })
  return frozenSelectionPolicy(spec.defaultSelected, rules)
}

export function selectionKey(spec: SelectionSpec): string {
  const rules = [...spec.rules]
    .sort((left, right) => left.id.localeCompare(right.id) || left.kind.localeCompare(right.kind))
    .map(rule => `${rule.kind}:${rule.id}:${rule.selected ? '1' : '0'}`)
  return JSON.stringify([spec.shareInstance, spec.syntheticRoot, spec.defaultSelected ? 1 : 0, rules])
}
