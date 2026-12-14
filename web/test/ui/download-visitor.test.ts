import { afterEach, describe, expect, it, vi } from 'vitest'
import macosRelease from '../../../testdata/release/macos-dmg.json'
import { createDownloadVisitor, detectVisitorEnvironment } from '../../src/ui/portal/console/download-visitor'
import { planClientDownloads } from '../../src/ui/portal/console/download-options'
import { collectReleaseDownloads } from '../../src/ui/portal/console/release-downloads'

const mac = detectVisitorEnvironment({
  userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/134.0.0.0',
  platform: 'MacIntel',
})
const manifest = collectReleaseDownloads(macosRelease.version, macosRelease.images.map(image => image.filename))

describe('Mac download architecture', () => {
  afterEach(() => { vi.useRealTimers() })

  it.each([['arm', 'arm64'], ['x86', 'amd64']])('resolves %s once on demand and retains the other choices', async (architecture, arch) => {
    const getHighEntropyValues = vi.fn(async () => ({ architecture, bitness: '64' }))
    const source = createDownloadVisitor(mac, { platform: 'macOS', getHighEntropyValues })
    expect(getHighEntropyValues).not.toHaveBeenCalled()
    const resolved = await source.resolve?.()
    expect(resolved?.arch).toBe(arch)
    expect(await source.resolve?.()).toBe(resolved)
    expect(getHighEntropyValues).toHaveBeenCalledExactlyOnceWith(['architecture', 'bitness'])
    const { primary, groups } = planClientDownloads(manifest, resolved ?? mac)
    expect(primary).toMatchObject({
      kind: 'macos', showChipHint: false, downloads: { assets: [{ arch, notarization: 'notarized' }] },
    })
    expect(groups.flatMap(group => group.assets)).toHaveLength(manifest.assets.length - 1)
    expect(groups[0]?.guidance).toBe('warn-per-asset')
    expect(groups[0]?.notice).toBe('guide')
  })

  it('keeps a choice for withheld, ambiguous, rejected or stalled hints', async () => {
    vi.useFakeTimers()
    for (const getHighEntropyValues of [
      async () => ({}),
      async () => ({ architecture: 'arm' }),
      async () => ({ architecture: 'x86', bitness: '32' }),
      async () => ({ architecture: 'other', bitness: '64' }),
      async () => { throw new Error('denied') },
      () => new Promise<never>(() => {}),
    ]) {
      const pending = createDownloadVisitor(mac, { getHighEntropyValues }).resolve?.()
      await vi.runAllTimersAsync()
      expect(await pending).toBe(mac)
      expect(vi.getTimerCount()).toBe(0)
    }
    const { primary, groups } = planClientDownloads(manifest, mac)
    expect(primary).toMatchObject({ kind: 'macos', showChipHint: true })
    expect(groups[0]).toMatchObject({ guidance: 'warn-group', notice: 'guide' })
  })

  it('skips unsupported browsers, other platforms and known CPUs', () => {
    const hints = { getHighEntropyValues: vi.fn() }
    expect(createDownloadVisitor(mac, {}).resolve).toBeUndefined()
    expect(createDownloadVisitor(mac, { ...hints, platform: 'Windows' }).resolve).toBeUndefined()
    expect(createDownloadVisitor({ ...mac, platform: 'linux' }, hints).resolve).toBeUndefined()
    expect(createDownloadVisitor({ ...mac, arch: 'arm64' }, hints).resolve).toBeUndefined()
  })

  it('retains a group status when the featured image already explains the warning', () => {
    const unsigned = collectReleaseDownloads(macosRelease.version, macosRelease.images
      .filter(image => image.distribution === 'unnotarized').map(image => image.filename))
    const { groups } = planClientDownloads(unsigned, { ...mac, arch: 'arm64' })
    expect(groups[0]).toMatchObject({ guidance: 'warn-group', notice: 'status' })
  })
})
