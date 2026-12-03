import { describe, expect, it, vi } from 'vitest'
import {
  detectInAppBrowser,
  resolveShareHandoffUrl,
  syncHandoffLocation,
} from '../../src/document/in-app-browser'

describe('in-app browser detection and handoff URLs', () => {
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

  it('preserves full http(s) share links and expands bare capability keys against pageUrl', () => {
    const pageUrl = 'https://windshare.test/?r=https%3A%2F%2Frelay.test'
    const fullLink = 'https://other.test/s/abc?r=https%3A%2F%2Fr1.test#secret-key'
    expect(resolveShareHandoffUrl(fullLink, pageUrl)).toBe(fullLink)
    expect(resolveShareHandoffUrl('  secret-key  ', pageUrl)).toBe(`${pageUrl}#secret-key`)
    expect(resolveShareHandoffUrl('#secret-key', pageUrl)).toBe(`${pageUrl}#secret-key`)
  })

  it('syncs same-origin share URLs into location while rejecting cross-origin mutation', () => {
    const location = { href: 'https://windshare.test/' }
    const replaceState = vi.fn((_state: unknown, _unused: string, url: string | URL | null | undefined) => {
      location.href = String(url)
    })
    const port = { location, history: { state: { keep: 1 }, replaceState } } as unknown as Window

    expect(syncHandoffLocation(port, 'https://windshare.test/#same-origin')).toBe(true)
    expect(location.href).toBe('https://windshare.test/#same-origin')
    expect(replaceState).toHaveBeenCalledTimes(1)

    // Already matching location needs no redundant history mutation.
    expect(syncHandoffLocation(port, 'https://windshare.test/#same-origin')).toBe(true)
    expect(replaceState).toHaveBeenCalledTimes(1)

    // Cross-origin URLs cannot use the host menu and must not touch history.
    expect(syncHandoffLocation(port, 'https://other-relay.test/#cross-origin')).toBe(false)
    expect(location.href).toBe('https://windshare.test/#same-origin')
    expect(replaceState).toHaveBeenCalledTimes(1)
  })
})
