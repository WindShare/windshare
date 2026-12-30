import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'
import clientReleases from '../../../testdata/release/client-downloads.json'
import macosRelease from '../../../testdata/release/macos-dmg.json'
import {
  renderHostedInstallerScript,
  resolveHostedInstallerDownloadBase,
  resolveOfficialDownloadsEnabled,
} from '../../build/release-downloads'
import {
  createOfficialDownloadsStore,
  OFFICIAL_DOWNLOADS_MANIFEST_PATH,
  type OfficialDownloadsFailureDetail,
} from '../../src/ui/portal/console/official-downloads'
import {
  buildQuickInstallCommand,
  collectReleaseDownloads,
  featuredMacDownloads,
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  groupReleaseAssets,
  hasMultipleArchesForTarget,
  hasMultipleFormatsForAsset,
  macInstallGuidance,
  parseReleaseDownloadAsset,
  parseReleaseDownloadsPayload,
  selectDownloadTarget,
  selectRecommendedAsset,
} from '../../src/ui/portal/console/release-downloads'
import { detectVisitorEnvironment } from '../../src/ui/portal/console/download-visitor'
import { en } from '../../src/ui/portal/locales/en'
import { zh } from '../../src/ui/portal/locales/zh'

const RELEASE_ASSETS_V013 = [
  'SHA256SUMS-linux-x64',
  'SHA256SUMS-windows-x64',
  'windshare-network.json',
  'windshare-cli-v0.1.3-linux-x64.zip',
  'windshare-v0.1.3-source.zip',
  'windshare-cli-v0.1.3-windows-x64.zip',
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
  it.each(clientReleases)('preserves published filenames and normalizes CPU labels for $version', ({ version, cli, desktop }) => {
    const manifest = collectReleaseDownloads(version, [...desktop, ...cli])
    for (const [kind, names] of Object.entries({ cli, desktop })) {
      const assets = manifest.assets.filter(asset => asset.kind === kind)
      expect(assets.map(asset => asset.href).sort()).toEqual(names.map(name => `/downloads/${version}/${name}`).sort())
      expect(new Set(assets.map(asset => asset.arch))).toEqual(new Set(['x64', 'arm64']))
    }
  })

  it('collects only published client binaries with immutable versioned /downloads/ routes', () => {
    const manifest = collectReleaseDownloads('v0.1.3', RELEASE_ASSETS_V013)
    expect(manifest).toEqual({
      version: 'v0.1.3',
      checksumsHref: '/downloads/v0.1.3/SHA256SUMS',
      assets: [
        {
          kind: 'cli',
          platform: 'windows',
          arch: 'x64',
          format: 'zip',
          filename: 'windshare-cli-v0.1.3-windows-x64.zip',
          href: '/downloads/v0.1.3/windshare-cli-v0.1.3-windows-x64.zip',
        },
        {
          kind: 'cli',
          platform: 'linux',
          arch: 'x64',
          format: 'zip',
          filename: 'windshare-cli-v0.1.3-linux-x64.zip',
          href: '/downloads/v0.1.3/windshare-cli-v0.1.3-linux-x64.zip',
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
        'windshare-cli-v0.1.8-darwin-arm64.tar.gz',
        'windshare-cli-v0.1.8-darwin-arm64.tar.gz',
        'windshare-cli-v0.1.8-windows-x64.zip',
        'wsrelay-v0.1.8-linux-amd64.tar.gz',
      ],
    })).toEqual({
      version: 'v0.1.8',
      checksumsHref: '/downloads/v0.1.8/SHA256SUMS',
      assets: [
        {
          kind: 'cli',
          platform: 'windows',
          arch: 'x64',
          format: 'zip',
          filename: 'windshare-cli-v0.1.8-windows-x64.zip',
          href: '/downloads/v0.1.8/windshare-cli-v0.1.8-windows-x64.zip',
        },
        {
          kind: 'cli',
          platform: 'macos',
          arch: 'arm64',
          format: 'tar.gz',
          filename: 'windshare-cli-v0.1.8-darwin-arm64.tar.gz',
          href: '/downloads/v0.1.8/windshare-cli-v0.1.8-darwin-arm64.tar.gz',
        },
      ],
    })

    expect(parseReleaseDownloadsPayload(null)).toBeUndefined()
    expect(parseReleaseDownloadsPayload([])).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v01.0.0', files: ['windshare-cli-v01.0.0-linux-x64.tar.gz'] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: [] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: [123] })).toBeUndefined()
    expect(parseReleaseDownloadsPayload({ version: 'v0.1.8', files: ['windshare-v0.1.8-source.zip'] })).toBeUndefined()
  })

  it('ranks desktop packages before CLI archives and prefers native installers over zips', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'windshare-cli-v0.2.0-windows-x64.zip',
      'windshare-desktop-v0.2.0-windows-x64.zip',
      'windshare-desktop-v0.2.0-windows-x64.msi',
      'windshare-desktop-v0.2.0-darwin-arm64.dmg',
      'windshare-cli-v0.2.0-linux-x64.zip',
    ])
    expect(manifest.assets.map(asset => [asset.kind, asset.platform, asset.arch, asset.filename])).toEqual([
      ['desktop', 'windows', 'x64', 'windshare-desktop-v0.2.0-windows-x64.msi'],
      ['desktop', 'windows', 'x64', 'windshare-desktop-v0.2.0-windows-x64.zip'],
      ['desktop', 'macos', 'arm64', 'windshare-desktop-v0.2.0-darwin-arm64.dmg'],
      ['cli', 'windows', 'x64', 'windshare-cli-v0.2.0-windows-x64.zip'],
      ['cli', 'linux', 'x64', 'windshare-cli-v0.2.0-linux-x64.zip'],
    ])
  })

  it('rejects non-client artifacts and unsafe filenames', () => {
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-v0.1.3-source.zip')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'wsrelay-v0.1.3-linux-amd64.tar.gz')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'SHA256SUMS')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-cli-v0.1.3-windows-x64.zip.sha256')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', '../windshare-cli-v0.1.3-windows-x64.zip')).toBeUndefined()
    expect(parseReleaseDownloadAsset('v0.1.3', 'windshare-cli-v0.1.4-windows-x64.zip')).toBeUndefined()
  })

  it('recommends one notarized DMG per chip while preserving alternative downloads', () => {
    const { version, images } = macosRelease
    const manifest = collectReleaseDownloads(version, images.map(image => image.filename))
    expect(manifest.assets).toHaveLength(images.length)
    for (const { arch, distribution, filename } of images) {
      expect(manifest.assets).toContainEqual(expect.objectContaining({
        filename, arch, platform: 'macos', kind: 'desktop', format: 'dmg', notarization: distribution,
      }))
    }
    const preference = { preferredKind: 'desktop', allowOtherKind: true } as const
    const unknownCpu = { platform: 'macos', arch: undefined } as const
    expect(selectDownloadTarget(manifest, unknownCpu, preference)).toEqual({
      kind: 'architecture-choice',
      assets: [
        expect.objectContaining({ arch: 'arm64', notarization: 'notarized' }),
        expect.objectContaining({ arch: 'x64', notarization: 'notarized' }),
      ],
    })
    const intel = { platform: 'macos', arch: 'x64' } as const
    expect(selectRecommendedAsset(manifest, intel, preference)).toMatchObject({
      arch: 'x64', notarization: 'notarized',
    })
    const partial = collectReleaseDownloads(version, images
      .filter(image => image.arch === 'arm64' && image.distribution === 'unnotarized')
      .map(image => image.filename))
    expect(selectDownloadTarget(partial, unknownCpu, preference)).toEqual({
      kind: 'architecture-choice', assets: [expect.objectContaining({ arch: 'arm64', notarization: 'unnotarized' })],
    })
    expect(selectDownloadTarget(partial, intel, preference)).toBeUndefined()
  })

  it('scopes first-launch warnings to the DMGs in each download group', () => {
    const { version, images } = macosRelease
    const manifest = collectReleaseDownloads(version, images.map(image => image.filename))
    const target = selectDownloadTarget(manifest, { platform: 'macos', arch: undefined }, {
      preferredKind: 'desktop', allowOtherKind: true,
    })
    const featured = featuredMacDownloads(target)
    const alternatives = manifest.assets.filter(asset => !featured.assets.includes(asset))
    expect(featured.guidance).toBe('standard')
    expect(macInstallGuidance(alternatives)).toBe('warn-group')

    const mixed = [
      ...featured.assets.filter(asset => asset.arch === 'arm64'),
      ...alternatives.filter(asset => asset.arch === 'x64'),
    ]
    expect(macInstallGuidance(mixed)).toBe('warn-per-asset')
    const single = selectDownloadTarget({ ...manifest, assets: mixed }, { platform: 'macos', arch: 'arm64' }, {
      preferredKind: 'desktop', allowOtherKind: true,
    })
    expect(featuredMacDownloads(single).guidance).toBe('standard')

    const archives = collectReleaseDownloads(version, [`windshare-desktop-${version}-darwin-arm64.tar.gz`])
    expect(macInstallGuidance(archives.assets)).toBeUndefined()
    expect(macInstallGuidance([...alternatives, ...archives.assets])).toBe('warn-per-asset')
  })

  it('prefers Apple Silicon for CLI-only macOS releases when the browser omits the CPU', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'SHA256SUMS',
      'wsrelay-v0.2.0-linux-amd64.tar.gz',
      'windshare-v0.2.0-source.zip',
      'windshare-cli-v0.2.0-darwin-x64.tar.gz',
      'windshare-cli-v0.2.0-darwin-arm64.tar.gz',
      'windshare-cli-v0.2.0-linux-arm64.tar.gz',
      'windshare-cli-v0.2.0-linux-x64.tar.gz',
      'windshare-cli-v0.2.0-windows-arm64.zip',
      'windshare-cli-v0.2.0-windows-x64.zip',
    ])
    expect(manifest.assets.map(asset => asset.filename)).toEqual([
      'windshare-cli-v0.2.0-windows-x64.zip',
      'windshare-cli-v0.2.0-windows-arm64.zip',
      'windshare-cli-v0.2.0-darwin-arm64.tar.gz',
      'windshare-cli-v0.2.0-darwin-x64.tar.gz',
      'windshare-cli-v0.2.0-linux-x64.tar.gz',
      'windshare-cli-v0.2.0-linux-arm64.tar.gz',
    ])
    const macBrowser = detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/134.0.0.0 Safari/537.36',
      platform: 'MacIntel',
    })
    expect(macBrowser).toEqual({ platform: 'macos', arch: undefined })
    expect(selectRecommendedAsset(manifest, macBrowser, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-cli-v0.2.0-darwin-arm64.tar.gz')
  })
})

function validManifestResponse(): Response {
  return new Response(JSON.stringify({
    version: 'v0.1.9',
    files: ['windshare-cli-v0.1.9-windows-x64.zip'],
  }), {
    status: 200,
    headers: { 'Content-Type': 'application/json; charset=utf-8' },
  })
}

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
    await store.prefetch()
    await store.load()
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
        return validManifestResponse()
      },
    })
    const snapshots: string[] = []
    const unsubscribe = store.subscribe(() => snapshots.push(store.getSnapshot().status))

    expect(store.getSnapshot()).toEqual({ status: 'idle' })
    await Promise.all([store.prefetch(), store.load(), store.prefetch()])
    await store.load()
    await store.prefetch()
    unsubscribe()

    expect(calls).toBe(1)
    expect(seenUrls).toEqual([OFFICIAL_DOWNLOADS_MANIFEST_PATH])
    expect(snapshots).toEqual(['loading', 'ready'])
    expect(store.getSnapshot()).toEqual({
      status: 'ready',
      manifest: {
        version: 'v0.1.9',
        checksumsHref: '/downloads/v0.1.9/SHA256SUMS',
        assets: [{
          kind: 'cli',
          platform: 'windows',
          arch: 'x64',
          format: 'zip',
          filename: 'windshare-cli-v0.1.9-windows-x64.zip',
          href: '/downloads/v0.1.9/windshare-cli-v0.1.9-windows-x64.zip',
        }],
      },
    })
  })

  it('latches permanent failures (404, SPA HTML fallback, bad JSON, invalid payload) without retrying on explicit load', async () => {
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
    ]

    for (const testCase of cases) {
      let calls = 0
      const details: OfficialDownloadsFailureDetail[] = []
      const store = createOfficialDownloadsStore({
        enabled: true,
        fetchImpl: () => {
          calls += 1
          return testCase.response()
        },
        onUnavailable: (_reason, detail) => details.push(detail),
      })
      await store.prefetch()
      await store.load()
      await store.load()
      expect(calls).toBe(1)
      expect(store.getSnapshot()).toEqual({ status: 'unavailable' })
      expect(details).toEqual([{
        reason: testCase.expectedReason,
        transient: false,
        trigger: 'prefetch',
        retryable: false,
      }])
    }
  })

  it('recovers on explicit load after a speculative prefetch transient failure without retrying on repeat prefetch', async () => {
    const transientCases: readonly {
      readonly fail: (init?: RequestInit) => Promise<Response>
      readonly expectedReason: string
    }[] = [
      {
        fail: async () => {
          throw new TypeError('offline')
        },
        expectedReason: 'TypeError',
      },
      {
        fail: async () => new Response(null, { status: 503 }),
        expectedReason: 'http_503',
      },
      {
        fail: async () => new Response(null, { status: 429 }),
        expectedReason: 'http_429',
      },
      {
        fail: async () => new Response(null, { status: 408 }),
        expectedReason: 'http_408',
      },
    ]

    for (const testCase of transientCases) {
      let calls = 0
      const details: OfficialDownloadsFailureDetail[] = []
      const store = createOfficialDownloadsStore({
        enabled: true,
        fetchImpl: (_input, init) => {
          calls += 1
          return calls === 1 ? testCase.fail(init) : Promise.resolve(validManifestResponse())
        },
        onUnavailable: (_reason, detail) => details.push(detail),
      })

      await store.prefetch()
      expect(store.getSnapshot()).toEqual({ status: 'unavailable' })
      expect(details).toEqual([{
        reason: testCase.expectedReason,
        transient: true,
        trigger: 'prefetch',
        retryable: true,
      }])

      // Repeat speculative hover/focus must not retry or spam requests.
      await store.prefetch()
      expect(calls).toBe(1)
      expect(store.getSnapshot()).toEqual({ status: 'unavailable' })

      // Explicit tab activation retries and transitions to ready.
      await store.load()
      expect(calls).toBe(2)
      expect(store.getSnapshot().status).toBe('ready')

      // Once ready, subsequent loads reuse the cached manifest.
      await store.load()
      expect(calls).toBe(2)
    }
  })

  it('classifies body-read timeout as timeout and mid-body stream disconnect as transient network error', async () => {
    let timeoutCalls = 0
    const timeoutDetails: OfficialDownloadsFailureDetail[] = []
    const timeoutStore = createOfficialDownloadsStore({
      enabled: true,
      timeoutMs: 10,
      fetchImpl: async (_input, init) => {
        timeoutCalls += 1
        if (timeoutCalls > 1) return validManifestResponse()
        const signal = init?.signal
        const headers = new Headers({ 'Content-Type': 'application/json' })
        return {
          ok: true,
          status: 200,
          headers,
          json: () => new Promise((_resolve, reject) => {
            signal?.addEventListener('abort', () => {
              reject(new DOMException('The operation was aborted.', 'AbortError'))
            }, { once: true })
          }),
        } as unknown as Response
      },
      onUnavailable: (_reason, detail) => timeoutDetails.push(detail),
    })

    await timeoutStore.prefetch()
    expect(timeoutStore.getSnapshot()).toEqual({ status: 'unavailable' })
    expect(timeoutDetails).toEqual([{
      reason: 'timeout',
      transient: true,
      trigger: 'prefetch',
      retryable: true,
    }])

    await timeoutStore.load()
    expect(timeoutCalls).toBe(2)
    expect(timeoutStore.getSnapshot().status).toBe('ready')

    let streamCalls = 0
    const streamDetails: OfficialDownloadsFailureDetail[] = []
    const streamStore = createOfficialDownloadsStore({
      enabled: true,
      fetchImpl: async () => {
        streamCalls += 1
        if (streamCalls > 1) return validManifestResponse()
        return {
          ok: true,
          status: 200,
          headers: new Headers({ 'Content-Type': 'application/json' }),
          json: async () => {
            throw new TypeError('network stream interrupted')
          },
        } as unknown as Response
      },
      onUnavailable: (_reason, detail) => streamDetails.push(detail),
    })

    await streamStore.prefetch()
    expect(streamDetails).toEqual([{
      reason: 'TypeError',
      transient: true,
      trigger: 'prefetch',
      retryable: true,
    }])
    await streamStore.load()
    expect(streamCalls).toBe(2)
    expect(streamStore.getSnapshot().status).toBe('ready')
  })

  it('bounds transient retries on explicit activation and latches unavailable once exhausted', async () => {
    let calls = 0
    const details: OfficialDownloadsFailureDetail[] = []
    const store = createOfficialDownloadsStore({
      enabled: true,
      maxTransientRetries: 2,
      fetchImpl: async () => {
        calls += 1
        return new Response(null, { status: 503 })
      },
      onUnavailable: (_reason, detail) => details.push(detail),
    })

    await store.prefetch()
    await store.prefetch()
    await store.load()
    await store.load()
    await store.load()
    await store.prefetch()

    expect(calls).toBe(3)
    expect(store.getSnapshot()).toEqual({ status: 'unavailable' })
    expect(details).toEqual([
      { reason: 'http_503', transient: true, trigger: 'prefetch', retryable: true },
      { reason: 'http_503', transient: true, trigger: 'load', retryable: true },
      { reason: 'http_503', transient: true, trigger: 'load', retryable: false },
    ])

    let singleShotCalls = 0
    const singleShotDetails: OfficialDownloadsFailureDetail[] = []
    const singleShotStore = createOfficialDownloadsStore({
      enabled: true,
      maxTransientRetries: 0,
      fetchImpl: async () => {
        singleShotCalls += 1
        return new Response(null, { status: 503 })
      },
      onUnavailable: (_reason, detail) => singleShotDetails.push(detail),
    })

    await singleShotStore.prefetch()
    await singleShotStore.load()
    expect(singleShotCalls).toBe(1)
    expect(singleShotDetails).toEqual([
      { reason: 'http_503', transient: true, trigger: 'prefetch', retryable: false },
    ])
  })
})

describe('portal release download recommendation', () => {
  it('detects desktop OS without misclassifying mobile browsers as Linux or macOS', () => {
    expect(detectVisitorEnvironment({
      userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36',
      platform: 'Win32',
    })).toEqual({ platform: 'windows', arch: 'x64' })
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
    const winVisitor = { platform: 'windows', arch: 'x64' } as const
    const macVisitor = { platform: 'macos', arch: 'arm64' } as const
    const linuxArmVisitor = { platform: 'linux', arch: 'arm64' } as const
    const linuxUnknownArchVisitor = { platform: 'linux', arch: undefined } as const

    expect(selectRecommendedAsset(cliOnly, winVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.href).toBe('/downloads/v0.1.3/windshare-cli-v0.1.3-windows-x64.zip')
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
    })?.filename).toBe('windshare-cli-v0.1.3-linux-x64.zip')

    const withDesktop = collectReleaseDownloads('v0.2.0', [
      'windshare-cli-v0.2.0-windows-x64.zip',
      'windshare-desktop-v0.2.0-windows-x64.msi',
      'windshare-desktop-v0.2.0-linux-x64.tar.gz',
      'windshare-desktop-v0.2.0-linux-x64.deb',
      'windshare-cli-v0.2.0-linux-arm64.zip',
    ])
    expect(selectRecommendedAsset(withDesktop, winVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-desktop-v0.2.0-windows-x64.msi')
    expect(selectRecommendedAsset(withDesktop, { platform: 'linux', arch: 'x64' }, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-desktop-v0.2.0-linux-x64.deb')
    const linuxDesktopGroup = groupReleaseAssets(withDesktop).find(group => group.key === 'desktop:linux')
    expect(linuxDesktopGroup?.assets.map(asset => formatAssetChipLabel(asset, linuxDesktopGroup.assets)))
      .toEqual(['x64 · deb', 'x64 · tar.gz'])
    expect(linuxDesktopGroup?.assets.map(asset => formatDownloadAction(en, asset, {
      includeArch: hasMultipleArchesForTarget(withDesktop, linuxDesktopGroup),
      includeFormat: hasMultipleFormatsForAsset(withDesktop.assets, asset),
    }))).toEqual(['Download for Linux (deb)', 'Download for Linux (tar.gz)'])
    const multiArchLinux = collectReleaseDownloads('v0.2.0', [
      'windshare-desktop-v0.2.0-linux-x64.deb',
      'windshare-desktop-v0.2.0-linux-x64.tar.gz',
      'windshare-desktop-v0.2.0-linux-arm64.deb',
      'windshare-desktop-v0.2.0-linux-arm64.tar.gz',
    ])
    const recommendedLinux = selectRecommendedAsset(multiArchLinux, { platform: 'linux', arch: 'x64' }, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })
    expect(recommendedLinux && formatDownloadAction(en, recommendedLinux, {
      includeArch: hasMultipleArchesForTarget(multiArchLinux, recommendedLinux),
      includeFormat: hasMultipleFormatsForAsset(multiArchLinux.assets, recommendedLinux),
    })).toBe('Download for Linux (x64 · deb)')
    expect(recommendedLinux && formatDownloadAction(zh, recommendedLinux, {
      includeArch: hasMultipleArchesForTarget(multiArchLinux, recommendedLinux),
      includeFormat: hasMultipleFormatsForAsset(multiArchLinux.assets, recommendedLinux),
    })).toBe('下载 Linux 版 (x64 · deb)')
    expect(selectRecommendedAsset(withDesktop, winVisitor, {
      preferredKind: 'cli',
      allowOtherKind: false,
    })?.filename).toBe('windshare-cli-v0.2.0-windows-x64.zip')
    expect(selectRecommendedAsset(withDesktop, linuxArmVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: true,
    })?.filename).toBe('windshare-cli-v0.2.0-linux-arm64.zip')
    expect(selectRecommendedAsset(withDesktop, linuxArmVisitor, {
      preferredKind: 'desktop',
      allowOtherKind: false,
    })).toBeUndefined()
  })

  it('formats distinct labels for desktop and CLI packages', () => {
    const manifest = collectReleaseDownloads('v0.2.0', [
      'windshare-cli-v0.2.0-windows-x64.zip',
      'windshare-desktop-v0.2.0-windows-x64.msi',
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
      'windshare-cli-v0.2.0-darwin-x64.tar.gz',
      'windshare-cli-v0.2.0-darwin-arm64.tar.gz',
      'windshare-cli-v0.2.0-linux-x64.tar.gz',
      'windshare-cli-v0.2.0-linux-arm64.tar.gz',
      'windshare-cli-v0.2.0-windows-x64.zip',
      'windshare-cli-v0.2.0-windows-arm64.zip',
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
    expect(buildQuickInstallCommand({ platform: 'linux', arch: 'x64' }, 'https://windshare.cc/'))
      .toBe('curl -fsSL https://windshare.cc/get-wind.sh | sh')
    expect(buildQuickInstallCommand({ platform: 'macos', arch: undefined }, 'https://evil.example;id'))
      .toBe('curl -fsSL https://ws.ourworld.top/get-wind.sh | sh')
    expect(buildQuickInstallCommand({ platform: 'windows', arch: 'x64' })).toBeUndefined()
  })

  it('deduplicates canonical extensions when checking whether an asset target has multiple formats', () => {
    const linuxTarget = { kind: 'desktop', platform: 'linux', arch: 'x64' } as const
    const sameFormatVariants = collectReleaseDownloads('v0.2.0', [
      'windshare-desktop-v0.2.0-linux-x64.deb',
      'windshare-desktop-v0.2.0-linux-x64.DEB',
    ])
    expect(sameFormatVariants.assets).toHaveLength(2)
    expect(hasMultipleFormatsForAsset(sameFormatVariants.assets, linuxTarget)).toBe(false)

    const macCliSameFormat = collectReleaseDownloads('v0.2.0', [
      'windshare-cli-v0.2.0-darwin-arm64.tar.gz',
      'windshare-cli-v0.2.0-macos-arm64.TAR.GZ',
    ])
    expect(macCliSameFormat.assets).toHaveLength(2)
    expect(hasMultipleFormatsForAsset(macCliSameFormat.assets, {
      kind: 'cli',
      platform: 'macos',
      arch: 'arm64',
    })).toBe(false)

    expect(parseReleaseDownloadAsset('v0.2.0', 'windshare-desktop-v0.2.0-linux-x64')).toBeUndefined()

    const distinctFormats = collectReleaseDownloads('v0.2.0', [
      'windshare-desktop-v0.2.0-linux-x64.deb',
      'windshare-desktop-v0.2.0-linux-AMD64.TAR.GZ',
    ])
    expect(hasMultipleFormatsForAsset(distinctFormats.assets, linuxTarget)).toBe(true)
  })
})
