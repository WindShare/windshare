import { describe, expect, it } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import {
  createTaskId,
  discoveryPathHintsForArtifact,
  policyFromSelectionSpec,
  selectionForResume,
  selectionKey,
  selectionSpecFromPolicy,
} from '../../src/transfer/selection'

describe('selection specification', () => {
  it('roundtrips selection policies with explicit overrides and deterministic keys', () => {
    const dirId = new Uint8Array(16).fill(1)
    const dirIdText = encodeBase64Url(dirId)
    const fileSkipId = new Uint8Array(16).fill(2)
    const fileSkipText = encodeBase64Url(fileSkipId)
    const fileKeepId = new Uint8Array(16).fill(3)
    const fileKeepText = encodeBase64Url(fileKeepId)

    const policy = new SelectionPolicy(false)
    policy.set(
      { kind: 'directory', id: dirId, idText: dirIdText, name: 'Photos' },
      ['root'],
      true,
    )
    policy.set(
      { kind: 'file', id: fileSkipId, idText: fileSkipText, name: 'skip.tmp', expectedSize: 10n },
      ['root', dirIdText],
      false,
    )

    const spec = selectionSpecFromPolicy('share-1', 'root', policy.snapshot())
    const restored = policyFromSelectionSpec(spec)
    expect(restored.defaultSelected).toBe(false)
    expect(restored.selected(
      { kind: 'file', id: fileKeepId, idText: fileKeepText, name: 'keep.jpg', expectedSize: 10n },
      ['root', dirIdText],
    )).toBe(true)
    expect(restored.selected(
      { kind: 'file', id: fileSkipId, idText: fileSkipText, name: 'skip.tmp', expectedSize: 10n },
      ['root', dirIdText],
    )).toBe(false)

    const specAgain = selectionSpecFromPolicy('share-1', 'root', restored)
    expect(selectionKey(specAgain)).toBe(selectionKey(spec))
  })

  it('shares parent links across mixed targets without changing exclusions or selection identity', () => {
    const id = (n: number) => new Uint8Array(16).fill(n)
    const text = (n: number) => encodeBase64Url(id(n))
    const root = text(1)
    const shared = text(2)
    const directory = { kind: 'directory' as const, id: id(3), idText: text(3), name: 'selected' }
    const file = { kind: 'file' as const, id: id(4), idText: text(4), name: 'report', expectedSize: 5n }
    const excluded = { ...file, id: id(5), idText: text(5), name: 'excluded' }
    const draft = new SelectionPolicy(false)
    draft.set(directory, [root, shared], true)
    draft.set(excluded, [root, shared, directory.idText], false)
    const single = draft.snapshot()
    expect(selectionForResume(selectionSpecFromPolicy('share', root, single), single).parentIdHints).toEqual({
      [directory.idText]: shared, [shared]: root,
    })

    draft.set(file, [root, shared], true)
    const policy = draft.snapshot()
    const spec = selectionSpecFromPolicy('share', root, policy)
    const stored = structuredClone(selectionForResume(spec, policy))
    expect(stored.parentIdHints).toEqual({
      [directory.idText]: shared, [file.idText]: shared, [shared]: root,
    })
    expect(selectionKey(stored)).toBe(selectionKey(spec))
    const restored = policyFromSelectionSpec(stored)
    expect(restored.parentAncestryHint(directory.idText)).toEqual([root, shared])
    expect(restored.parentAncestryHint(file.idText)).toEqual([root, shared])
    expect(restored.selected(excluded, [root, shared, directory.idText])).toBe(false)
    expect(restored.directorySelected(directory.idText, [root, shared])).toBe(true)
  })

  it('ignores broken parent chains without losing targets or valid sibling hints', () => {
    const text = (n: number) => encodeBase64Url(new Uint8Array(16).fill(n))
    const [root, a, b, other] = [text(1), text(2), text(3), text(4)] as const
    for (const parent of [other, a, text(0), 'not-an-identity', text(5)]) {
      const restored = policyFromSelectionSpec({
        shareInstance: 'share', syntheticRoot: root, defaultSelected: false,
        rules: [a, b].map(id => ({ kind: 'directory', id, selected: true })),
        parentIdHints: { [a]: other, [other]: parent, [b]: root },
      })
      expect(restored.directorySelected(a, [root])).toBe(true)
      expect(restored.parentAncestryHint(a)).toBeUndefined()
      expect(restored.parentAncestryHint(b)).toEqual([root])
    }
  })

  it('generates distinct URL-safe task identifiers', () => {
    const first = createTaskId()
    const second = createTaskId()
    expect(first).not.toBe(second)
    expect(first).toMatch(/^[A-Za-z0-9_-]{22}$/u)
  })

  it('derives path hints only for single-file or single-folder positive selections', () => {
    const fileId = new Uint8Array(16).fill(4)
    const fileIdText = encodeBase64Url(fileId)
    const dirId = new Uint8Array(16).fill(5)
    const dirIdText = encodeBase64Url(dirId)
    const excludedId = new Uint8Array(16).fill(6)
    const excludedIdText = encodeBase64Url(excludedId)

    const filePolicy = policyFromSelectionSpec({
      shareInstance: 'share-1',
      syntheticRoot: 'root',
      defaultSelected: false,
      rules: [{ kind: 'file', id: fileIdText, selected: true }],
    })
    expect(discoveryPathHintsForArtifact(filePolicy, {
      kind: 'original-file',
      name: 'cover.jpg',
      rootPath: ['Photos', 'Trip'],
      singleFileId: fileIdText,
      singleFilePath: ['Photos', 'Trip', 'cover.jpg'],
      singleFileSize: 128n,
    })).toEqual([{
      kind: 'file',
      idText: fileIdText,
      sourcePath: ['Photos', 'Trip', 'cover.jpg'],
    }])
    expect(discoveryPathHintsForArtifact(filePolicy, {
      kind: 'original-file',
      name: 'cover.jpg',
      singleFileId: 'mismatch',
      singleFilePath: ['Photos', 'Trip', 'cover.jpg'],
    })).toEqual([])

    const folderPolicy = policyFromSelectionSpec({
      shareInstance: 'share-1',
      syntheticRoot: 'root',
      defaultSelected: false,
      rules: [
        { kind: 'directory', id: dirIdText, selected: true },
        { kind: 'file', id: excludedIdText, selected: false },
      ],
    })
    expect(discoveryPathHintsForArtifact(folderPolicy, {
      kind: 'directory-tree',
      name: 'Trip',
      rootPath: ['Photos', 'Trip'],
    })).toEqual([{
      kind: 'directory',
      idText: dirIdText,
      sourcePath: ['Photos', 'Trip'],
    }])

    const wholeShare = new SelectionPolicy(true).snapshot()
    expect(discoveryPathHintsForArtifact(wholeShare, {
      kind: 'directory-tree',
      name: 'all',
      rootPath: ['Photos'],
    })).toEqual([])

    const multiTarget = policyFromSelectionSpec({
      shareInstance: 'share-1',
      syntheticRoot: 'root',
      defaultSelected: false,
      rules: [
        { kind: 'directory', id: dirIdText, selected: true },
        { kind: 'file', id: fileIdText, selected: true },
      ],
    })
    expect(discoveryPathHintsForArtifact(multiTarget, {
      kind: 'directory-tree',
      name: 'Trip',
      rootPath: ['Photos', 'Trip'],
    })).toEqual([])
  })
})
