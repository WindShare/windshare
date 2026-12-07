import { capabilityUrlRejection, type CapabilityUrlRejection } from '../ui/capability/location'
import { isPortalFragment } from '../ui/portal/navigation'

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
const DESKTOP_PATTERN = /WindowsWechat|MacWechat|UnifiedPC(?:Windows|Mac)Wechat|Windows NT/i
const MACINTOSH_PATTERN = /Macintosh/i
const MOBILE_WEBKIT_PATTERN = /\bMobile\//i
const MOBILE_LINUX_PATTERN = /Mobile|OpenHarmony|HarmonyOS/i

function detectPlatform(userAgent: string): InAppBrowserPlatform {
  if (IOS_PATTERN.test(userAgent)) return 'ios'
  if (ANDROID_PATTERN.test(userAgent)) return 'android'
  if (DESKTOP_PATTERN.test(userAgent)) return 'desktop'
  // iPadOS 13+ WKWebView desktop mode reports Macintosh alongside Mobile/... without iPad.
  if (MACINTOSH_PATTERN.test(userAgent)) {
    return MOBILE_WEBKIT_PATTERN.test(userAgent) ? 'ios' : 'desktop'
  }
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

export type BareKeyHandoffUrlBuilder = (bareKeyInput: string, pageUrl: string) => Promise<string>

export type ShareHandoffResolutionKind =
  | 'direct-url'
  | 'canonical-bare-key'
  | 'fallback-bare-key'

export type ShareHandoffRejectionReason =
  | CapabilityUrlRejection
  | 'invalid-url'
  | 'malformed-key'

export type ShareHandoffInputClassification =
  | Readonly<{ readonly kind: 'direct-url'; readonly shareUrl: string }>
  | Readonly<{ readonly kind: 'bare-key'; readonly bareKeyInput: string }>
  | Readonly<{ readonly kind: 'invalid'; readonly reason: ShareHandoffRejectionReason }>

export type BareKeyShareHandoffResult =
  | Readonly<{
      readonly kind: 'resolved'
      readonly shareUrl: string
      readonly resolution: Exclude<ShareHandoffResolutionKind, 'direct-url'>
    }>
  | Readonly<{
      readonly kind: 'invalid'
      readonly reason: ShareHandoffRejectionReason
    }>

// Match CryptoError codes structurally so landing and direct-link handoff avoid static crypto imports.
const MALFORMED_CAPABILITY_ERROR_CODES = new Set([
  'malformed-key',
  'malformed-link',
  'malformed-share-id',
  'missing-key',
])

function tryParseUrl(input: string): URL | null {
  try {
    return new URL(input)
  } catch {
    return null
  }
}

function normalizeBareKeyInput(capabilityInput: string): string {
  const trimmed = capabilityInput.trim()
  return trimmed.startsWith('#') ? trimmed.slice(1).trim() : trimmed
}

function validateShareHandoffUrl(url: URL, rawInput: string): ShareHandoffRejectionReason | null {
  // Match parseSuite02CapabilityLink and Go core/link: WHATWG URL repairs authority/path
  // backslashes into '/', whereas net/url does not. Rejecting '\' keeps URL identity unified.
  if (rawInput.includes('\\')) return 'invalid-url'
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return 'invalid-url'
  return capabilityUrlRejection(url)
}

function isMalformedCapabilityError(error: unknown): boolean {
  return error instanceof Error
    && error.name === 'CryptoError'
    && 'code' in error
    && typeof error.code === 'string'
    && MALFORMED_CAPABILITY_ERROR_CODES.has(error.code)
}

export function classifyShareHandoffInput(capabilityInput: string): ShareHandoffInputClassification {
  const trimmed = capabilityInput.trim()
  if (trimmed.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })

  const parsed = tryParseUrl(trimmed)
  if (parsed !== null) {
    const rejection = validateShareHandoffUrl(parsed, trimmed)
    if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
    return Object.freeze({ kind: 'direct-url', shareUrl: parsed.href })
  }

  // Malformed URL-like inputs (e.g. "https://[bad") must not fall through as bare capability keys.
  if (trimmed.includes('://')) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })

  const normalizedKey = normalizeBareKeyInput(trimmed)
  if (normalizedKey.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })
  if (isPortalFragment(`#${normalizedKey}`)) return Object.freeze({ kind: 'invalid', reason: 'portal-fragment' })
  return Object.freeze({ kind: 'bare-key', bareKeyInput: trimmed })
}

function fallbackBareKeyHandoff(normalizedKey: string, pageUrl: string): BareKeyShareHandoffResult {
  const resolved = tryParseUrl(pageUrl)
  if (resolved === null) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })
  resolved.hash = normalizedKey
  const rejection = validateShareHandoffUrl(resolved, resolved.href)
  if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
  return Object.freeze({
    kind: 'resolved',
    shareUrl: resolved.href,
    resolution: 'fallback-bare-key',
  })
}

async function defaultBuildBareKeyHandoffUrl(bareKeyInput: string, pageUrl: string): Promise<string> {
  // Load Suite-02 link derivation on demand so landing and direct-link handoff stay out of crypto chunks.
  const { buildSuite02BareKeyUrl } = await import('../crypto/suite02-link')
  return buildSuite02BareKeyUrl(bareKeyInput, pageUrl)
}

export async function resolveBareKeyShareHandoff(
  capabilityInput: string,
  pageUrl: string,
  buildBareKeyUrl: BareKeyHandoffUrlBuilder = defaultBuildBareKeyHandoffUrl,
): Promise<BareKeyShareHandoffResult> {
  const normalizedKey = normalizeBareKeyInput(capabilityInput)
  if (normalizedKey.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })
  if (isPortalFragment(`#${normalizedKey}`)) return Object.freeze({ kind: 'invalid', reason: 'portal-fragment' })

  try {
    const shareUrl = await buildBareKeyUrl(capabilityInput, pageUrl)
    const parsed = tryParseUrl(shareUrl)
    if (parsed === null) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })
    const rejection = validateShareHandoffUrl(parsed, shareUrl)
    if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
    return Object.freeze({
      kind: 'resolved',
      shareUrl: parsed.href,
      resolution: 'canonical-bare-key',
    })
  } catch (error: unknown) {
    if (isMalformedCapabilityError(error)) {
      return Object.freeze({ kind: 'invalid', reason: 'malformed-key' })
    }
    // Preserve fragment handoff when WebCrypto or the crypto chunk is unavailable (e.g.
    // HTTP LAN split-key links) so the external browser can still open a valid share URL.
    return fallbackBareKeyHandoff(normalizedKey, pageUrl)
  }
}

/**
 * Keep the share URL in window.location when same-origin so the host app's native
 * "Open in Browser" menu carries the E2EE fragment into the external browser.
 */
export function syncHandoffLocation(windowPort: LocationSyncPort, shareUrl: string): boolean {
  const target = tryParseUrl(shareUrl)
  if (target === null || validateShareHandoffUrl(target, shareUrl) !== null) return false
  if (windowPort.location.href === target.href) return true
  const current = tryParseUrl(windowPort.location.href)
  if (current === null || target.origin !== current.origin) return false
  try {
    windowPort.history.replaceState(windowPort.history.state, '', target.href)
    return windowPort.location.href === target.href
  } catch {
    return false
  }
}
