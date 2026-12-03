export type InAppBrowserApp = 'wechat' | 'qq'
export type InAppBrowserPlatform = 'ios' | 'android' | 'desktop' | 'mobile'

export interface InAppBrowser {
  readonly app: InAppBrowserApp
  readonly platform: InAppBrowserPlatform
}

export interface ExternalBrowserHandoff {
  readonly browser: InAppBrowser
  readonly shareUrl: string
  readonly canUseMenuHandoff: boolean
}

type LocationSyncPort = Pick<Window, 'location' | 'history'>

const WECHAT_PATTERN = /MicroMessenger\//i
// Match QQ's in-app WebView without catching standalone mobile QQ Browser (MQQBrowser/).
const QQ_IN_APP_PATTERN = /\bQQ\//i
const IOS_PATTERN = /iPhone|iPad|iPod/i
const ANDROID_PATTERN = /Android/i
const DESKTOP_PATTERN = /WindowsWechat|MacWechat|UnifiedPC(?:Windows|Mac)Wechat|Windows NT|Macintosh/i
const MOBILE_LINUX_PATTERN = /Mobile|OpenHarmony|HarmonyOS/i

function detectPlatform(userAgent: string): InAppBrowserPlatform {
  if (IOS_PATTERN.test(userAgent)) return 'ios'
  if (ANDROID_PATTERN.test(userAgent)) return 'android'
  if (DESKTOP_PATTERN.test(userAgent)) return 'desktop'
  if (/Linux/i.test(userAgent) && !MOBILE_LINUX_PATTERN.test(userAgent)) return 'desktop'
  return 'mobile'
}

export function detectInAppBrowser(userAgent: string): InAppBrowser | null {
  let app: InAppBrowserApp | null = null
  if (WECHAT_PATTERN.test(userAgent)) app = 'wechat'
  else if (QQ_IN_APP_PATTERN.test(userAgent)) app = 'qq'
  if (app === null) return null
  return Object.freeze({ app, platform: detectPlatform(userAgent) })
}

export function resolveShareHandoffUrl(capabilityInput: string, pageUrl: string): string {
  const trimmed = capabilityInput.trim()
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') return trimmed
  } catch {
    // Bare capability keys resolve against the current document origin and relay hints.
  }
  const normalizedKey = trimmed.replace(/^#/, '').trim()
  const resolved = new URL(pageUrl)
  resolved.hash = normalizedKey
  return resolved.href
}

/**
 * Keep the share URL in window.location when same-origin so the host app's native
 * "Open in Browser" menu carries the E2EE fragment into the external browser.
 */
export function syncHandoffLocation(windowPort: LocationSyncPort, shareUrl: string): boolean {
  if (windowPort.location.href === shareUrl) return true
  try {
    const target = new URL(shareUrl)
    const current = new URL(windowPort.location.href)
    if (target.origin !== current.origin) return false
    windowPort.history.replaceState(windowPort.history.state, '', target.href)
    return windowPort.location.href === target.href
  } catch {
    return false
  }
}
