import { decodeBase64Url, encodeBase64Url } from '../crypto/bytes'
import {
  frozenSelectionPolicy,
  type CanonicalSelectionRule,
  type FrozenSelectionPolicy,
} from '../catalog/selection'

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

export function policyFromSelectionSpec(spec: SelectionSpec): FrozenSelectionPolicy {
  const canonicalRules: CanonicalSelectionRule[] = spec.rules.map(rule => {
    const id = decodeBase64Url(rule.id)
    if (id === undefined) throw new TypeError('Invalid selection rule identity')
    return Object.freeze({ kind: rule.kind, id, selected: rule.selected })
  })
  return frozenSelectionPolicy(spec.defaultSelected, canonicalRules)
}

export function selectionKey(spec: SelectionSpec): string {
  const rules = [...spec.rules]
    .sort((left, right) => left.id.localeCompare(right.id) || left.kind.localeCompare(right.kind))
    .map(rule => `${rule.kind}:${rule.id}:${rule.selected ? '1' : '0'}`)
  return JSON.stringify([spec.shareInstance, spec.syntheticRoot, spec.defaultSelected ? 1 : 0, rules])
}
