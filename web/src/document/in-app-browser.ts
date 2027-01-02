import {
  hasExplicitSuite02ShareIdPath,
  hasSuite02ShareIdPathSegment,
  isValidSuite02CapabilityKeyFormat,
} from '../crypto/suite02-format'
import {
  validateCapabilityUrlEnvelope,
  type CapabilitySubmissionRejection,
  type CapabilityUrlEnvelopeRejection,
} from '../ui/capability/location'
import { isPortalFragment } from '../ui/portal/navigation'
import { pickupPageUrl } from '../ui/capability/pickup-input'

export type InAppBrowserApp = 'wechat' | 'qq'
export type InAppBrowserPlatform = 'ios' | 'android' | 'desktop' | 'mobile'

export interface InAppBrowser {
  readonly app: InAppBrowserApp
  readonly platform: InAppBrowserPlatform
}

export interface ExternalBrowserHandoff {
  readonly browser: InAppBrowser
  readonly kind: 'share' | 'pickup'
  readonly url: string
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
  | 'pickup'
  | 'direct-url'
  | 'canonical-bare-key'
  | 'fallback-bare-key'

export type ShareHandoffRejectionReason = CapabilitySubmissionRejection

export type ShareHandoffFailureReason =
  | 'share-id-resolution-failed'
  | 'webcrypto-unavailable'

export type ShareHandoffLocationClassification =
  | Readonly<{ readonly kind: 'direct-url'; readonly shareUrl: string }>
  | Readonly<{ readonly kind: 'invalid'; readonly reason: CapabilityUrlEnvelopeRejection }>

export type BareKeyShareHandoffResult =
  | Readonly<{
      readonly kind: 'resolved'
      readonly shareUrl: string
      readonly resolution: Exclude<ShareHandoffResolutionKind, 'direct-url' | 'pickup'>
    }>
  | Readonly<{
      readonly kind: 'invalid'
      readonly reason: ShareHandoffRejectionReason
    }>
  | Readonly<{
      readonly kind: 'failed'
      readonly reason: ShareHandoffFailureReason
      readonly error?: unknown
    }>

// Match CryptoError codes structurally so landing and direct-link handoff stay out of crypto derivation chunks.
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

function cryptoErrorCode(error: unknown): string | null {
  return error instanceof Error
    && error.name === 'CryptoError'
    && 'code' in error
    && typeof error.code === 'string'
    ? error.code
    : null
}

function isMalformedCapabilityError(error: unknown): boolean {
  const code = cryptoErrorCode(error)
  return code !== null && MALFORMED_CAPABILITY_ERROR_CODES.has(code)
}

/**
 * Classify an in-app address-bar share URL without enforcing Suite-02 syntax so
 * truncated or corrupted links still hand off to the external browser's explicit failure view.
 */
export function classifyShareHandoffLocation(locationUrl: string): ShareHandoffLocationClassification {
  const trimmed = locationUrl.trim()
  if (trimmed.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })

  const parsed = tryParseUrl(trimmed)
  if (parsed === null) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })

  const rejection = validateCapabilityUrlEnvelope(parsed, trimmed)
  if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
  return Object.freeze({ kind: 'direct-url', shareUrl: parsed.href })
}

function fallbackBareKeyHandoff(
  normalizedKey: string,
  pageUrl: string,
  error: unknown,
): BareKeyShareHandoffResult {
  const resolved = tryParseUrl(pageUrl)
  if (resolved === null) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })
  resolved.hash = normalizedKey
  const rejection = validateCapabilityUrlEnvelope(resolved, resolved.href)
  if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
  if (!isValidSuite02CapabilityKeyFormat(normalizedKey)) {
    return Object.freeze({ kind: 'invalid', reason: 'malformed-key' })
  }
  // Never synthesize a root `/#<key>` link when share ID derivation fails: every
  // receiver rejects capability URLs that lack a valid share ID route segment.
  if (!hasExplicitSuite02ShareIdPath(resolved.pathname)) {
    const reason: ShareHandoffFailureReason = cryptoErrorCode(error) === 'webcrypto-unavailable'
      ? 'webcrypto-unavailable'
      : 'share-id-resolution-failed'
    return Object.freeze({ kind: 'failed', reason, error })
  }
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
    const rejection = validateCapabilityUrlEnvelope(parsed, shareUrl)
    if (rejection !== null) return Object.freeze({ kind: 'invalid', reason: rejection })
    if (!hasSuite02ShareIdPathSegment(parsed.pathname)) {
      return Object.freeze({ kind: 'failed', reason: 'share-id-resolution-failed' })
    }
    return Object.freeze({
      kind: 'resolved',
      shareUrl: parsed.href,
      resolution: 'canonical-bare-key',
    })
  } catch (error: unknown) {
    if (isMalformedCapabilityError(error)) {
      return Object.freeze({ kind: 'invalid', reason: 'malformed-key' })
    }
    // Preserve fragment handoff when WebCrypto or the crypto chunk is unavailable ONLY
    // if pageUrl already carries an explicit split-key share ID (e.g. HTTP LAN split-key
    // links) so the external browser or CLI still receives a valid share URL.
    return fallbackBareKeyHandoff(normalizedKey, pageUrl, error)
  }
}

/**
 * The host's menu opens window.location. A share needs its fragment, whereas
 * pickup may only hand off the credential-free entry on this deployment.
 */
export function syncHandoffLocation(windowPort: LocationSyncPort, url: string): boolean {
  const target = tryParseUrl(url)
  if (target === null) return false
  const current = tryParseUrl(windowPort.location.href)
  if (current === null || target.origin !== current.origin) return false
  const rejection = validateCapabilityUrlEnvelope(target, url)
  if (rejection !== null && !(rejection === 'empty-fragment' && url === pickupPageUrl(current.href))) return false
  if (current.href === target.href) return true
  try {
    windowPort.history.replaceState(windowPort.history.state, '', target.href)
    return windowPort.location.href === target.href
  } catch {
    return false
  }
}
