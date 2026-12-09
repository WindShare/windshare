import { describe, expect, it, vi } from 'vitest'
import { capabilityFromInput } from '../../src/application/browser-share/capability-input'
import { CryptoError } from '../../src/crypto/errors'
import {
  encodeSuite02CapabilityKey,
  parseSuite02CapabilityLink,
} from '../../src/crypto/suite02-link'
import {
  classifyShareHandoffInput,
  detectInAppBrowser,
  resolveBareKeyShareHandoff,
  syncHandoffLocation,
} from '../../src/document/in-app-browser'

describe('in-app browser detection', () => {
  it.each([
    [
      'Android WeChat XWeb',
      'Mozilla/5.0 (Linux; Android 14; 23116PN5BC) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/116.0.0.0 Mobile Safari/537.36 XWEB/1160117 MMWEBSDK/20231202 MicroMessenger/8.0.47.2560(0x28002F35) WeChat/arm64 Weixin NetType/WIFI Language/zh_CN ABI/arm64',
      { app: 'wechat', platform: 'android' },
    ],
    [
      'iOS WeChat iPhone',
      'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48(0x1800302c) NetType/WIFI Language/zh_CN',
      { app: 'wechat', platform: 'ios' },
    ],
    [
      'iOS WeChat iPad',
      'Mozilla/5.0 (iPad; CPU OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48',
      { app: 'wechat', platform: 'ios' },
    ],
    [
      'iPadOS 13+ desktop-mode WeChat',
      'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48(0x1800302c) NetType/WIFI Language/zh_CN',
      { app: 'wechat', platform: 'ios' },
    ],
    [
      'iPadOS 13+ desktop-mode QQ',
      'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 QQ/9.0.50.612 V1_IPH_SQ_9.0.50',
      { app: 'qq', platform: 'ios' },
    ],
    [
      'macOS generic desktop WeChat without MacWechat token',
      'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/116.0.0.0 Safari/537.36 MicroMessenger/4.0.0',
      { app: 'wechat', platform: 'desktop' },
    ],
    [
      'HarmonyOS WeChat',
      'Mozilla/5.0 (Phone; OpenHarmony 5.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36 MicroMessenger/8.0.50',
      { app: 'wechat', platform: 'mobile' },
    ],
    [
      'Windows WeChat desktop',
      'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/116.0.0.0 Safari/537.36 NetType/WIFI MicroMessenger/7.0.20.1781(0x6700143B) WindowsWechat(0x63090a13) UnifiedPCWindowsWechat(0xf2540213) XWEB/9129 Flue',
      { app: 'wechat', platform: 'desktop' },
    ],
    [
      'macOS WeChat desktop',
      'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/116.0.0.0 Safari/537.36 MicroMessenger/6.8.0(0x16080000) MacWechat/3.8.5',
      { app: 'wechat', platform: 'desktop' },
    ],
    [
      'Linux WeChat desktop',
      'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/116.0.0.0 Safari/537.36 MicroMessenger/4.0.0',
      { app: 'wechat', platform: 'desktop' },
    ],
    [
      'iOS QQ in-app WebView',
      'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 QQ/9.0.50.612 V1_IPH_SQ_9.0.50',
      { app: 'qq', platform: 'ios' },
    ],
    [
      'Android QQ in-app WebView',
      'Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/120.0.0.0 Mobile Safari/537.36 V1_AND_SQ_9.0.50 QQ/9.0.50.14505',
      { app: 'qq', platform: 'android' },
    ],
  ])('classifies %s accurately', (_label, userAgent, expected) => {
    expect(detectInAppBrowser(userAgent)).toEqual(expected)
  })

  it.each([
    [
      'Desktop Chrome',
      'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36',
    ],
    [
      'iOS Safari',
      'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1',
    ],
    [
      'Standalone mobile QQ Browser',
      'Mozilla/5.0 (Linux; U; Android 14; zh-cn) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/109.0.5414.86 MQQBrowser/14.9 Mobile Safari/537.36',
    ],
    [
      'Empty UA',
      '',
    ],
  ])('does not gate normal browser: %s', (_label, userAgent) => {
    expect(detectInAppBrowser(userAgent)).toBeNull()
  })
})

describe('in-app browser handoff URLs', () => {

  it('classifies direct share links, bare keys, and invalid inputs synchronously', () => {
    const fullLink = 'https://other.test/s/abc?r=https%3A%2F%2Fr1.test#secret-key'

    expect(classifyShareHandoffInput(`  ${fullLink}  `)).toEqual({
      kind: 'direct-url',
      shareUrl: fullLink,
    })
    expect(classifyShareHandoffInput('  HTTPS://OTHER.TEST:443/s/abc#secret-key  ')).toEqual({
      kind: 'direct-url',
      shareUrl: 'https://other.test/s/abc#secret-key',
    })
    expect(classifyShareHandoffInput('\u0000https://other.test/app/tVW-68OSeLBZ\r\nTpU-/.#secret\tkey\u001f')).toEqual({
      kind: 'direct-url',
      shareUrl: 'https://other.test/app/tVW-68OSeLBZTpU-/#secretkey',
    })
    expect(classifyShareHandoffInput('https://other.test#secret-key')).toEqual({
      kind: 'direct-url',
      shareUrl: 'https://other.test/#secret-key',
    })
    expect(classifyShareHandoffInput('https://windshare.test\\AbCdEfGhIjKlMnOp#secret-key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https:\\\\windshare.test\\AbCdEfGhIjKlMnOp#secret-key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https://windshare.test/AbCdEfGhIjKlMnOp\\#secret-key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https://windshare.test/AbCdEfGhIjKlMnOp?r=https://r.test\\#secret-key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https://windshare.test/AbCdEfGhIjKlMnOp#secret\\bad')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https://windshare.test/donate')).toEqual({
      kind: 'invalid',
      reason: 'donate-route',
    })
    expect(classifyShareHandoffInput('https://windshare.test/donate/#secret-key')).toEqual({
      kind: 'invalid',
      reason: 'donate-route',
    })
    expect(classifyShareHandoffInput('https://windshare.test/')).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(classifyShareHandoffInput('https://windshare.test/#')).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(classifyShareHandoffInput('https://windshare.test/#features')).toEqual({
      kind: 'invalid',
      reason: 'portal-fragment',
    })
    expect(classifyShareHandoffInput('https://example.com/page')).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(classifyShareHandoffInput('javascript:alert(1)')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('ftp://files.test/share#key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('https://[invalid-host#key')).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(classifyShareHandoffInput('#')).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(classifyShareHandoffInput('  #   ')).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(classifyShareHandoffInput('#cli')).toEqual({
      kind: 'invalid',
      reason: 'portal-fragment',
    })
    expect(classifyShareHandoffInput('  bare-key  ')).toEqual({
      kind: 'bare-key',
      bareKeyInput: 'bare-key',
    })
    expect(classifyShareHandoffInput('bare\\key')).toEqual({
      kind: 'bare-key',
      bareKeyInput: 'bare\\key',
    })
  })

  it('expands bare Suite-02 capability keys into canonical share URLs accepted by external browsers', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(7), new Uint8Array(16).fill(9))
    const cases = [
      {
        label: 'root path',
        pageUrl: 'https://windshare.test/',
        input: `  ${key.encoded}  `,
        expected: `https://windshare.test/${key.shareId}#${key.encoded}`,
      },
      {
        label: 'root path with leading # and relay hint',
        pageUrl: 'https://windshare.test/?r=https%3A%2F%2Frelay.test',
        input: ` # ${key.encoded} `,
        expected: `https://windshare.test/${key.shareId}?r=https%3A%2F%2Frelay.test#${key.encoded}`,
      },
      {
        label: 'root path with node alias hint and copied BOM/space',
        pageUrl: 'https://windshare.test/?n=cn1',
        input: `\ufeff${key.encoded}\u3000`,
        expected: `https://windshare.test/${key.shareId}?n=cn1#${key.encoded}`,
      },
      {
        label: 'subpath deployment with trailing slash',
        pageUrl: 'https://windshare.test/app/',
        input: key.encoded,
        expected: `https://windshare.test/app/${key.shareId}#${key.encoded}`,
      },
      {
        label: 'subpath deployment without trailing slash',
        pageUrl: 'https://windshare.test/app',
        input: key.encoded,
        expected: `https://windshare.test/app/${key.shareId}#${key.encoded}`,
      },
      {
        label: '16-char subpath directory with trailing slash',
        pageUrl: 'https://windshare.test/my-windshare-app/',
        input: key.encoded,
        expected: `https://windshare.test/my-windshare-app/${key.shareId}#${key.encoded}`,
      },
      {
        label: 'existing split-key bare link with matching shareId',
        pageUrl: `https://windshare.test/${key.shareId}?n=cn1`,
        input: key.encoded,
        expected: `https://windshare.test/${key.shareId}?n=cn1#${key.encoded}`,
      },
      {
        label: 'existing subpath split-key bare link with matching shareId',
        pageUrl: `https://windshare.test/app/${key.shareId}?r=https%3A%2F%2Frelay.test`,
        input: key.encoded,
        expected: `https://windshare.test/app/${key.shareId}?r=https%3A%2F%2Frelay.test#${key.encoded}`,
      },
      {
        label: 'existing matching shareId with trailing slash',
        pageUrl: `https://windshare.test/${key.shareId}/?n=cn1`,
        input: key.encoded,
        expected: `https://windshare.test/${key.shareId}/?n=cn1#${key.encoded}`,
      },
    ]

    for (const item of cases) {
      const resolved = await resolveBareKeyShareHandoff(item.input, item.pageUrl)
      expect(resolved, item.label).toEqual({
        kind: 'resolved',
        shareUrl: item.expected,
        resolution: 'canonical-bare-key',
      })
      if (resolved.kind !== 'resolved') throw new Error(`Expected resolved handoff for ${item.label}`)
      const externalParsed = await capabilityFromInput(resolved.shareUrl, resolved.shareUrl)
      const normalParsed = await capabilityFromInput(item.input, item.pageUrl)
      expect(externalParsed, item.label).toEqual(normalParsed)
    }
  })

  it('preserves an explicit mismatched bare-link shareId rather than silently substituting shares', async () => {
    const shareA = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const shareB = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(3), new Uint8Array(16).fill(4))
    const bareLinkA = `https://windshare.test/${shareA.shareId}?n=cn1`

    const resolved = await resolveBareKeyShareHandoff(shareB.encoded, bareLinkA)
    expect(resolved).toEqual({
      kind: 'resolved',
      shareUrl: `${bareLinkA}#${shareB.encoded}`,
      resolution: 'canonical-bare-key',
    })
    if (resolved.kind !== 'resolved') throw new Error('Expected resolved handoff')
    await expect(parseSuite02CapabilityLink(resolved.shareUrl)).rejects.toMatchObject({
      code: 'malformed-share-id',
    })
  })

  it('rejects malformed or empty bare keys while preserving fallback handoff when WebCrypto is unavailable', async () => {
    const pageUrl = 'https://windshare.test/?r=https%3A%2F%2Frelay.test'
    expect(await resolveBareKeyShareHandoff('#', pageUrl)).toEqual({
      kind: 'invalid',
      reason: 'empty-fragment',
    })
    expect(await resolveBareKeyShareHandoff('#features', pageUrl)).toEqual({
      kind: 'invalid',
      reason: 'portal-fragment',
    })
    expect(await resolveBareKeyShareHandoff('  malformed-key  ', pageUrl)).toEqual({
      kind: 'invalid',
      reason: 'malformed-key',
    })
    expect(await resolveBareKeyShareHandoff('#malformed-key', pageUrl)).toEqual({
      kind: 'invalid',
      reason: 'malformed-key',
    })

    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(5), new Uint8Array(16).fill(6))
    const splitBareUrl = `http://192.168.1.10:8484/${key.shareId}`
    const webCryptoError = new CryptoError('webcrypto-unavailable', 'WebCrypto is not available')
    const unavailableCrypto = vi.fn(async () => {
      throw webCryptoError
    })
    const chunkError = new TypeError('Failed to fetch dynamically imported module')
    const failingChunk = vi.fn(async () => {
      throw chunkError
    })
    expect(await resolveBareKeyShareHandoff(key.encoded, splitBareUrl, unavailableCrypto)).toEqual({
      kind: 'resolved',
      shareUrl: `${splitBareUrl}#${key.encoded}`,
      resolution: 'fallback-bare-key',
    })
    expect(await resolveBareKeyShareHandoff(
      key.encoded,
      `https://windshare.test/${key.shareId}?n=cn1`,
      failingChunk,
    )).toEqual({
      kind: 'resolved',
      shareUrl: `https://windshare.test/${key.shareId}?n=cn1#${key.encoded}`,
      resolution: 'fallback-bare-key',
    })
    // Without an explicit split-key shareId in pageUrl, never synthesize a root /#<key> dead link.
    for (const rootOrSubpath of [
      'https://windshare.test/',
      pageUrl,
      'https://windshare.test/app/',
      'https://windshare.test/my-windshare-app/',
    ]) {
      expect(await resolveBareKeyShareHandoff(key.encoded, rootOrSubpath, failingChunk), rootOrSubpath).toEqual({
        kind: 'failed',
        reason: 'share-id-resolution-failed',
        error: chunkError,
      })
    }
    expect(await resolveBareKeyShareHandoff(key.encoded, new URL('/', splitBareUrl).href, unavailableCrypto)).toEqual({
      kind: 'failed',
      reason: 'webcrypto-unavailable',
      error: webCryptoError,
    })
    expect(await resolveBareKeyShareHandoff('not-a-valid-key', 'https://windshare.test/', failingChunk)).toEqual({
      kind: 'invalid',
      reason: 'malformed-key',
    })
    expect(await resolveBareKeyShareHandoff('not-a-valid-key', splitBareUrl, unavailableCrypto)).toEqual({
      kind: 'invalid',
      reason: 'malformed-key',
    })
    expect(await resolveBareKeyShareHandoff(
      key.encoded,
      pageUrl,
      async () => `https://windshare.test/#${key.encoded}`,
    )).toEqual({
      kind: 'failed',
      reason: 'share-id-resolution-failed',
    })
    expect(await resolveBareKeyShareHandoff(key.encoded, 'https://windshare.test/donate', unavailableCrypto)).toEqual({
      kind: 'invalid',
      reason: 'donate-route',
    })
    expect(await resolveBareKeyShareHandoff('bare\\key', splitBareUrl, unavailableCrypto)).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
    expect(await resolveBareKeyShareHandoff(
      key.encoded,
      pageUrl,
      async () => `HTTPS://WINDSHARE.TEST:443/${key.shareId}#${key.encoded}`,
    )).toEqual({
      kind: 'resolved',
      shareUrl: `https://windshare.test/${key.shareId}#${key.encoded}`,
      resolution: 'canonical-bare-key',
    })
    expect(await resolveBareKeyShareHandoff(
      key.encoded,
      pageUrl,
      async () => `https://windshare.test\\${key.shareId}#${key.encoded}`,
    )).toEqual({
      kind: 'invalid',
      reason: 'invalid-url',
    })
  })

  it('syncs valid same-origin share URLs into location while rejecting donate, fragmentless, portal, and cross-origin URLs', () => {
    const location = { href: 'https://windshare.test/' }
    const replaceState = vi.fn((_state: unknown, _unused: string, url: string | URL | null | undefined) => {
      location.href = String(url)
    })
    const port = { location, history: { state: { keep: 1 }, replaceState } } as unknown as Window

    // Fragmentless current URL, /donate routes, portal anchors, and backslash URLs must never sync.
    expect(syncHandoffLocation(port, 'https://windshare.test/')).toBe(false)
    expect(syncHandoffLocation(port, 'https://windshare.test/donate')).toBe(false)
    expect(syncHandoffLocation(port, 'https://windshare.test/donate#secret')).toBe(false)
    expect(syncHandoffLocation(port, 'https://windshare.test/#features')).toBe(false)
    expect(syncHandoffLocation(port, 'https://windshare.test\\AbCdEfGhIjKlMnOp#same-origin')).toBe(false)
    expect(location.href).toBe('https://windshare.test/')
    expect(replaceState).not.toHaveBeenCalled()

    // Harmless query backslashes on the current landing URL do not block syncing a valid share URL.
    location.href = 'https://windshare.test/?utm=a\\b'
    expect(syncHandoffLocation(port, 'https://windshare.test/AbCdEfGhIjKlMnOp#same-origin')).toBe(true)
    expect(location.href).toBe('https://windshare.test/AbCdEfGhIjKlMnOp#same-origin')
    expect(replaceState).toHaveBeenCalledTimes(1)

    // Already matching valid share location needs no redundant history mutation.
    expect(syncHandoffLocation(port, 'https://windshare.test/AbCdEfGhIjKlMnOp#same-origin')).toBe(true)
    expect(replaceState).toHaveBeenCalledTimes(1)

    // Cross-origin URLs cannot use the host menu and must not touch history.
    expect(syncHandoffLocation(port, 'https://other-relay.test/AbCdEfGhIjKlMnOp#cross-origin')).toBe(false)
    expect(location.href).toBe('https://windshare.test/AbCdEfGhIjKlMnOp#same-origin')
    expect(replaceState).toHaveBeenCalledTimes(1)
  })
})
