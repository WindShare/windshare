import { describe, expect, it } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { projectDraft, scopeSelection, shareIdentityFromRoot } from '../../src/ui/draft/model'
import type { BrowsePage } from '../../src/application/browser-share/gateway'

const id = (value: number) => new Uint8Array(16).fill(value)
const root = { id: id(1), idText: encodeBase64Url(id(1)), path: [], ancestry: [encodeBase64Url(id(1))] }
const folder = { kind: 'directory' as const, id: id(2), idText: encodeBase64Url(id(2)), name: 'Photos' }
const photo = { kind: 'file' as const, id: id(3), idText: encodeBase64Url(id(3)), name: 'portrait.jpg', expectedSize: 512n }
const page = (entries: BrowsePage['entries'], facts: Partial<BrowsePage> = {}): BrowsePage =>
  ({ directory: root, pageIndex: 0, pageCount: 1, omittedCount: 0n, entries, ...facts })

describe('authenticated share identity and selection draft', () => {
  it('uses authenticated whole-root page count and omissions rather than one visible row', () => {
    expect(shareIdentityFromRoot(page([photo]), 'share')).toMatchObject({ kind: 'photo', name: photo.name })
    expect(shareIdentityFromRoot(page([{ ...photo, expectedSize: 65n * 1024n * 1024n }]), 'share')).toMatchObject({ kind: 'file', name: photo.name })
    expect(shareIdentityFromRoot(page([{ ...photo, name: 'archive.7z' }]), 'share')).toMatchObject({ kind: 'file', name: 'archive.7z' })
    expect(shareIdentityFromRoot(page([photo], { pageCount: 2, omittedCount: undefined }), 'share').kind).toBe('browser')
    expect(shareIdentityFromRoot(page([photo], { omittedCount: undefined }), 'share').kind).toBe('browser')
    expect(shareIdentityFromRoot(page([photo], { omittedCount: 1n }), 'share').kind).toBe('browser')
    expect(shareIdentityFromRoot(page([folder]), 'share')).toMatchObject({
      kind: 'browser', singleFolder: true, name: 'Photos', homeDirectoryId: folder.idText,
    })
  })

  it('scopes a folder by identity while preserving its authenticated hierarchy', () => {
    const child = { ...folder, path: ['Photos'], ancestry: [...root.ancestry, folder.idText] }
    const selection = scopeSelection(child)
    expect(selection.snapshot().canonicalRules).toMatchObject([{ kind: 'directory', selected: true }])
    expect(selection.selected(photo, child.ancestry)).toBe(true)
    expect(selection.selected(photo, root.ancestry)).toBe(false)
    expect(projectDraft('scope', child, selection, null)).toMatchObject({
      scope: 'current-folder', label: 'Photos', empty: false,
    })
  })

  it('keeps explicit emptiness and cross-page exclusions independent of visible file totals', () => {
    const selection = new SelectionPolicy(false)
    selection.set(folder, root.ancestry, true)
    selection.set(photo, [...root.ancestry, folder.idText], false)
    expect(projectDraft('selection', root, selection, null)).toMatchObject({
      label: { kind: 'selection', folders: 1, files: 0 }, excludedItems: 1, empty: false,
    })
    selection.set(folder, root.ancestry, false)
    expect(projectDraft('selection', root, selection, null)).toMatchObject({
      scope: 'selected', empty: true, excludedItems: 0,
    })
  })
})
