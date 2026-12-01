import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'
import {
  renderHostedInstallerScript,
  resolveHostedInstallerDownloadBase,
  resolveOfficialDownloadsEnabled,
} from '../../build/release-downloads'
import {
  createOfficialDownloadsStore,
  OFFICIAL_DOWNLOADS_MANIFEST_PATH,
} from '../../src/ui/portal/console/official-downloads'
import {
  buildQuickInstallCommand,
  collectReleaseDownloads,
  detectVisitorEnvironment,
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  groupReleaseAssets,
  hasMultipleArchesForTarget,
  parseReleaseDownloadAsset,
  parseReleaseDownloadsPayload,
  selectRecommendedAsset,
} from '../../src/ui/portal/console/release-downloads'
import { en } from '../../src/ui/portal/locales/en'
import { zh } from '../../src/ui/portal/locales/zh'

const RELEASE_ASSETS_V013 = [
  'SHA256SUMS-linux-amd64',
  'SHA256SUMS-windows-amd64',
  'windshare-network.json',
  'windshare-v0.1.3-linux-amd64.zip',
  'windshare-v0.1.3-source.zip',
  'windshare-v0.1.3-windows-amd64.zip',
] as const

describe('build hosted installer configuration', () => {
  it('disables official downloads by default and rejects non-boolean values', () => {
    expect(resolveOfficialDownloadsEnabled({})).toBe(false)
    expect(resolveOfficialDownloadsEnabled({ WIND_OFFICIAL_DOWNLOADS: '  ' })).toBe(false)
    expect(resolveOfficialDownloadsEnabled({ WIND_OFFICIAL_DOWNLOADS: 'false' })).toBe(false)
    expect(resolveOfficialDownloadsEnabled({ WIND_OFFICIAL_DOWNLOADS: 'true' })).toBe(true)
    expect(() => resolveOfficialDownloadsEnabled({ WIND_OFFICIAL_DOWNLOADS: '1' }))
      .toThrow(/must be "true" or "false"/)
  })

  it('stamps hosted get-wind.sh with mirror base without pinning a static release version', () => {
    const raw = readFileSync(new URL('../../../scripts/install/get-wind.sh', import.meta.url), 'utf8')
    const hosted = renderHostedInstallerScript(raw)
    expect(hosted).toContain('DEFAULT_DOWNLOAD_BASE="https://ws.ourworld.top/downloads"')
    expect(hosted).not.toContain('DEFAULT_VERSION=')
    expect(resolveHostedInstallerDownloadBase({})).toBe('https://ws.ourworld.top/downloads')
    expect(resolveHostedInstallerDownloadBase({ WIND_RELEASE_INSTALLER_DOWNLOAD_BASE: 'https://mirror.example/downloads/' }))
      .toBe('https://mirror.example/downloads')
    expect(() => resolveHostedInstallerDownloadBase({ WIND_RELEASE_INSTALLER_DOWNLOAD_BASE: 'http://insecure.example/downloads' }))
      .toThrow(/Invalid download base URL/)
    expect(() => renderHostedInstallerScript('#!/usr/bin/env sh\n')).toThrow(/missing DEFAULT_DOWNLOAD_BASE/)
  })
})

describe('runtime release downloads manifest parsing', () => {
  it('collects only published client binaries with immutable versioned /downloads/ routes', () => {
    const manifest = collectReleaseDownloads('v0.1.3', RELEASE_ASSETS_V013)
    expect(manifest).toEqual({
      version: 'v0.1.3',
      assets: [
        {
          kind: 'cli',
          platform: 'windows',
          arch: 'amd64',
          filename: 'windshare-v0.1.3-windows-amd64.zip',
          href: '/downloads/v0.1.3/windshare-v0.1.3-windows-amd64.zip',
        },
        {
          kind: 'cli',
          platform: 'linux',
          arch: 'amd64',
          filename: 'windshare-v0.1.3-linux-amd64.zip',
          href: '/downloads/v0.1.3/windshare-v0.1.3-linux-amd64.zip',
        },
      ],
    })
  })

  it('fails closed on invalid version or missing client assets', () => {
    expect(() => collectReleaseDownloads('latest', RELEASE_ASSETS_V013)).toThrow(/Invalid release version/)
    expect(() => collectReleaseDownloads('v0.1.3', ['windshare-v0.1.3-source.zip', 'windshare-network.json']))
      .toThrow(/No client download assets/)
  })

  it('validates minimal JSON manifest payloads and rejects malformed inputs', () => {
    expect(parseReleaseDownloadsPayload({
      version: 'v0.1.8',
      files: [
        'windshare-v0.1.8-darwin-arm64.tar.gz',
        'windshare-v0.1.8-darwin-arm64.tar.gz',
        'windshare-v0.1.8-windows-amd64.zip',
        'wsrelay-v0.1.8-linux-amd64.tar.gz',
      ],
    })).toEqual({
      version: 'v0.1.8',
      assets: [
        {
          kind: 'cli',
          platform: 'windows',
          arch: 'amd64',
          filename: 'windshare-v0.1.8-windows-amd64.zip',
          href: '/downloads/v0.1.8/windshare-v0.1.8-windows-amd64.zip',
        },
        {
          kind: 'cli',
          platform: 'macos',
          arch: 'arm64',
          filename: 'windshare-v0.1.8-darwin-arm64.tar.gz',
          href: '/downloads/v0.1.8/windshare-v0.1.8-darwin-arm64.tar.gz',
        },
      ],
    })

    expect(parseReleaseDownloadsPayload(null)).toBeUndefined()
    expect(parseReleaseDownloadsPayload([])).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v01.0.0', files: ['windshare-v01.0.0-linux-amd64.tar.gz'] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: [] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: [123] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: ['windshare-v0.1.8-source.zip'] })).toBeUndefined()
  })

  it('ranks desktop packages before CLI archives and prefers native installers over zips', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'windshare-v0.2.0-windows-amd64.zip',
      'windshare-desktop-v0.2.0-windows-x64.zip',
      'windshare-desktop-v0.2.0-windows-amd64.msi',
      'windshare-desktop-v0.2.0-darwin-arm64.dmg',
      'windshare-v0.2.0-linux-amd64.zip',
    ])
    expect(manifest.assets.map(asset => [asset.kind, asset.platform, asset.arch, asset.filename])).toEqual([
      ['desktop', 'windows', 'amd64', 'windshare-desktop-v0.2.0-windows-amd64.msi'],
      ['desktop', 'windows', 'amd64', 'windshare-desktop-v0.2.0-windows-x64.zip'],
      ['desktop', 'macos', 'arm64', 'windshare-desktop-v0.2.0-darwin-arm64.dmg'],
      ['cli', 'windows', 'amd64', 'windshare-v0.2.0-windows-amd64.zip'],
      ['cli', 'linux', 'amd64', 'windshare-v0.2.0-linux-amd64.zip'],
    ])
  })

  it('rejects non-client artifacts and unsafe filenames', () => {
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-v0.1.3-source.zip')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'wsrelay-v0.1.3-linux-amd64.tar.gz')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'SHA256SUMS')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-v0.1.3-windows-amd64.zip.sha256')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', '../windshare-v0.1.3-windows-amd64.zip')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-v0.1.4-windows-amd64.zip')).toBeUndefined()
  })

  it('orders Apple Silicon before Intel on macOS and recommends arm64 when macOS UA omits arch', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'SHA256SUMS',
      'wsrelay-v0.2.0-linux-amd64.tar.gz',
      'windshare-v0.2.0-source.zip',
      'windshare-v0.2.0-darwin-amd64.tar.gz',
      'windshare-v0.2.0-darwin-arm64.tar.gz',
      'windshare-v0.2.0-linux-arm64.tar.gz',
      'windshare-v0.2.0-linux-amd64.tar.gz',
      'windshare-v0.2.0-windows-arm64.zip',
      'windshare-v0.2.0-windows-amd64.zip',
    ])
    expect(manifest.assets.map(asset => asset.filename)).toEqual([
      'windshare-v0.2.0-windows-amd64.zip',
      'windshare-v0.2.0-windows-arm64.zip',
      'windshare-v0.2.0-darwin-arm64.tar.gz',
      'windshare-v0.2.0-darwin-amd64.tar.gz',
      'windshare-v0.2.0-linux-amd64.tar.gz',
      'windshare-v0.2.0-linux-arm64.tar.gz',
    ])
    const macBrowser = detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/134.0.0.0 Safari/537.36',
      platform: 'MacIntel',
    })
    expect(macBrowser).toEqual({ platform: 'macos', arch: undefined })
    expect(selectRecommendedAsset(manifest, macBrowser, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-v0.2.0-darwin-arm64.tar.gz')
  })
})

describe('official downloads runtime store', () => {
  it('stays disabled without fetching on self-hosted and local builds', async () => {
    let calls = 0
    const store = createOfficialDownloadsStore({
      enabled: false,
      fetchImpl: async () => {
        calls += 1
        return new Response('{}')
      },
    })
    expect(store.getSnapshot()).toEqual({ status: 'disabled' })
    await store.ensureLoaded()
    expect(calls).toBe(0)
    expect(store.getSnapshot()).toEqual({ status: 'disabled' })
  })

  it('loads /downloads/manifest.json lazily once and deduplicates concurrent callers', async () => {
    let calls = 0
    const seenUrls: string[] = []
    const store = createOfficialDownloadsStore({
      enabled: true,
      fetchImpl: async input => {
        calls += 1
        seenUrls.push(String(input))
        return new Response(JSON.stringify({
          version: 'v0.1.9',
          files: ['windshare-v0.1.9-windows-amd64.zip'],
        }), {
          status: 200,
          headers: { 'Content-Type': 'application/json; charset=utf-8' },
        })
      },
    })
    const snapshots: string[] = []
    const unsubscribe = store.subscribe(() => snapshots.push(store.getSnapshot().status))

    expect(store.getSnapshot()).toEqual({ status: 'idle' })
    await Promise.all([store.ensureLoaded(), store.ensureLoaded()])
    await store.ensureLoaded()
    unsubscribe()

    expect(calls).toBe(1)
    expect(seenUrls).toEqual([OFFICIAL_DOWNLOADS_MANIFEST_PATH])
    expect(snapshots).toEqual(['loading', 'ready'])
    expect(store.getSnapshot()).toEqual({
      status: 'ready',
      manifest: {
        version: 'v0.1.9',
        assets: [{
          kind: 'cli',
          platform: 'windows',
          arch: 'amd64',
          filename: 'windshare-v0.1.9-windows-amd64.zip',
          href: '/downloads/v0.1.9/windshare-v0.1.9-windows-amd64.zip',
        }],
      },
    })
  })

  it('degrades cleanly to unavailable on 404, SPA HTML fallback, bad JSON, invalid payload, or network failure', async () => {
    const cases: readonly { readonly response: () => Promise<Response>; readonly expectedReason: string }[] = [
      { response: async () => new Response(null, { status: 404 }), expectedReason: 'http_404' },
      {
        response: async () => new Response('<html>spa</html>', {
          status: 200,
          headers: { 'Content-Type': 'text/html; charset=utf-8' },
        }),
        expectedReason: 'html_fallback',
      },
      {
        response: async () => new Response('{not-json', {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
        expectedReason: 'invalid_json',
      },
      {
        response: async () => new Response(JSON.stringify({ version: 'v0.1.9', files: [] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
        expectedReason: 'invalid_manifest',
      },
      {
        response: async () => {
          throw new TypeError('offline')
        },
        expectedReason: 'TypeError',
      },
    ]

    for (const testCase of cases) {
      const reasons: string[] = []
      const store = createOfficialDownloadsStore({
        enabled: true,
        fetchImpl: () => testCase.response(),
        onUnavailable: reason => reasons.push(reason),
      })
      await store.ensureLoaded()
      expect(store.getSnapshot()).toEqual({ status: 'unavailable' })
      expect(reasons).toEqual([testCase.expectedReason])
    }
  })
})

describe('portal release download recommendation', () => {
  it('detects desktop OS without misclassifying mobile browsers as Linux or macOS', () => {
    expect(detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36',
      platform: 'Win32',
    })).toEqual({ platform: 'windows', arch: 'amd64' })
    expect(detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (X11; Linux aarch64; rv:136.0) Gecko/20100101 Firefox/136.0',
      platform: 'Linux aarch64',
    })).toEqual({ platform: 'linux', arch: 'arm64' })
    expect(detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Mobile',
      platform: 'Linux armv8l',
    })).toEqual({ platform: undefined, arch: undefined })
    expect(detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile',
      platform: 'iPhone',
    })).toEqual({ platform: undefined, arch: undefined })
  })

  it('recommends matching desktop first, falls back to CLI when allowed, and avoids cross-OS or cross-arch guesses', () => {
    const cliOnly = collectReleaseDownloads('v0.1.3', RELEASE_ASSETS_V013)
    const winVisitor = { platform: 'windows', arch: 'amd64' } as const
    const macVisitor = { platform: 'macos', arch: 'arm64' } as const
    const linuxArmVisitor = { platform: 'linux', arch: 'arm64' } as const
    const linuxUnknownArchVisitor = { platform: 'linux', arch: undefined } as const

    expect(selectRecommendedAsset(cliOnly, winVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.href).toBe('/downloads/v0.1.3/windshare-v0.1.3-windows-amd64.zip')
    expect(selectRecommendedAsset(cliOnly, macVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })).toBeUndefined()
    expect(selectRecommendedAsset(cliOnly, linuxArmVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })).toBeUndefined()
    expect(selectRecommendedAsset(cliOnly, linuxArmVisitor, {
      preferredKind: 'cli',
      allowOtherKind: false,
    })).toBeUndefined()
    expect(selectRecommendedAsset(cliOnly, linuxUnknownArchVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-v0.1.3-linux-amd64.zip')

    const withDesktop = collectReleaseDownloads('v0.2.0', [
      'windshare-v0.2.0-windows-amd64.zip',
      'windshare-desktop-v0.2.0-windows-amd64.msi',
      'windshare-desktop-v0.2.0-linux-amd64.AppImage',
      'windshare-v0.2.0-linux-arm64.zip',
    ])
    expect(selectRecommendedAsset(withDesktop, winVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-desktop-v0.2.0-windows-amd64.msi')
    expect(selectRecommendedAsset(withDesktop, winVisitor, {
      preferredKind: 'cli',
      allowOtherKind: false,
    })?.filename).toBe('windshare-v0.2.0-windows-amd64.zip')
    expect(selectRecommendedAsset(withDesktop, linuxArmVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-v0.2.0-linux-arm64.zip')
    expect(selectRecommendedAsset(withDesktop, linuxArmVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: false,
    })).toBeUndefined()
  })

  it('formats distinct labels for desktop and CLI packages', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'windshare-v0.2.0-windows-amd64.zip',
      'windshare-desktop-v0.2.0-windows-amd64.msi',
    ])
    const [desktop, cli] = manifest.assets
    expect(desktop && formatDownloadAction(zh, desktop)).toBe('下载 Windows 版')
    expect(cli && formatDownloadAction(zh, cli)).toBe('下载 Windows CLI')
    expect(cli && formatDownloadAction(zh, cli, { includeArch: true })).toBe('下载 Windows CLI (x64)')
    expect(desktop && formatAssetLabel(en, desktop)).toBe('Windows')
    expect(cli && formatAssetLabel(en, cli)).toBe('Windows CLI')
  })

  it('groups architectures per platform and builds Unix quick-install commands', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'windshare-v0.2.0-darwin-amd64.tar.gz',
      'windshare-v0.2.0-darwin-arm64.tar.gz',
      'windshare-v0.2.0-linux-amd64.tar.gz',
      'windshare-v0.2.0-linux-arm64.tar.gz',
      'windshare-v0.2.0-windows-amd64.zip',
      'windshare-v0.2.0-windows-arm64.zip',
    ])
    const groups = groupReleaseAssets(manifest)
    expect(groups.map(group => [group.key, group.assets.map(asset => formatAssetChipLabel(asset, group.assets))])).toEqual([
      ['cli:windows', ['x64', 'ARM64']],
      ['cli:macos', ['ARM64', 'x64']],
      ['cli:linux', ['x64', 'ARM64']],
    ])
    expect(hasMultipleArchesForTarget(manifest, { kind: 'cli', platform: 'macos' })).toBe(true)
    expect(buildQuickInstallCommand({ platform: 'macos', arch: undefined }, 'https://ws.ourworld.top'))
      .toBe('curl -fsSL https://ws.ourworld.top/get-wind.sh | sh')
    expect(buildQuickInstallCommand({ platform: 'linux', arch: 'amd64' }, 'https://windshare.cc/'))
      .toBe('curl -fsSL https://windshare.cc/get-wind.sh | sh')
    expect(buildQuickInstallCommand({ platform: 'macos', arch: undefined }, 'https://evil.example;id'))
      .toBe('curl -fsSL https://ws.ourworld.top/get-wind.sh | sh')
    expect(buildQuickInstallCommand({ platform: 'windows', arch: 'amd64' })).toBeUndefined()
  })
})
