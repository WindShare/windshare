import {
  hasExplicitSuite02ShareIdPath,
  hasSuite02ShareIdPathSegment,
  isValidSuite02CapabilityKeyFormat,
} from '../../crypto/suite02-format'
import { isDonatePathname } from '../donate/route'
import { isPortalFragment } from '../portal/navigation'

import { requestsBrowserTrace, TRACE_QUERY_PARAMETER } from './intake'

export interface CapturedLocation {
  readonly capabilityInput: string | null
  readonly pageUrl: string
  readonly diagnosticsRequested?: boolean
}

export interface BrowserLocationCapture extends CapturedLocation {
  readonly diagnosticsRequested: boolean
}

export interface LocationCaptureOptions {
  readonly onSecurityMilestone?: (milestone: 'location-cleared') => void
}

type LocationPort = Pick<Window, 'location' | 'history'>
type LocationEventsPort = LocationPort & Pick<Window, 'addEventListener' | 'removeEventListener'>

export type CapabilityUrlRejection = 'donate-route' | 'empty-fragment' | 'portal-fragment'

export type CapabilityUrlEnvelopeRejection = CapabilityUrlRejection | 'invalid-url'

export type CapabilitySubmissionRejection =
  | CapabilityUrlEnvelopeRejection
  | 'malformed-share-id'
  | 'malformed-key'

export type CapabilitySubmissionClassification =
  | Readonly<{ readonly kind: 'direct-url'; readonly shareUrl: string }>
  | Readonly<{ readonly kind: 'bare-key'; readonly bareKeyInput: string }>
  | Readonly<{ readonly kind: 'invalid'; readonly reason: CapabilitySubmissionRejection }>

/** Single source of truth separating share-capability URLs from reserved routes and portal anchors. */
export function capabilityUrlRejection(url: URL): CapabilityUrlRejection | null {
  if (isDonatePathname(url.pathname)) return 'donate-route'
  if (url.hash.length <= 1) return 'empty-fragment'
  if (isPortalFragment(url.hash)) return 'portal-fragment'
  return null
}

/**
 * Validate the URL envelope shared across address-bar handoff, location sync, and
 * interactive form submissions without enforcing Suite-02 route/key syntax.
 */
export function validateCapabilityUrlEnvelope(
  url: URL,
  rawInput: string,
): CapabilityUrlEnvelopeRejection | null {
  // Match parseSuite02CapabilityLink and Go core/link: WHATWG URL repairs authority/path
  // backslashes into '/', whereas net/url does not. Rejecting '\' keeps URL identity unified.
  if (rawInput.includes('\\')) return 'invalid-url'
  if ((url.protocol !== 'http:' && url.protocol !== 'https:') || url.host.length === 0) {
    return 'invalid-url'
  }
  return capabilityUrlRejection(url)
}

/**
 * True when `href` addresses an explicit bare share ID route (split-key bare link or
 * post-erase reload). Canonical share URLs never carry a trailing slash, so 16-character
 * subpath deployments (e.g. `/windshare-portal/`) remain on the portal.
 */
export function isShareRouteUrl(href: string): boolean {
  try {
    const url = new URL(href)
    return !isDonatePathname(url.pathname) && hasExplicitSuite02ShareIdPath(url.pathname)
  } catch {
    return false
  }
}

function tryParseUrl(input: string): URL | null {
  try {
    return new URL(input)
  } catch {
    return null
  }
}

/**
 * Fast, crypto-free Suite-02 syntax classifier shared by normal-browser and in-app
 * interactive submission forms so typos, truncated links, and unrelated `#anchor` URLs
 * fail inline before loading receiver runtime or entering external-browser handoff.
 */
export function classifyCapabilitySubmission(input: string): CapabilitySubmissionClassification {
  const trimmed = input.trim()
  if (trimmed.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })

  const parsed = tryParseUrl(trimmed)
  if (parsed !== null) {
    const envelopeRejection = validateCapabilityUrlEnvelope(parsed, trimmed)
    if (envelopeRejection !== null) {
      return Object.freeze({ kind: 'invalid', reason: envelopeRejection })
    }
    if (!hasSuite02ShareIdPathSegment(parsed.pathname)) {
      return Object.freeze({ kind: 'invalid', reason: 'malformed-share-id' })
    }
    if (!isValidSuite02CapabilityKeyFormat(parsed.hash.slice(1))) {
      return Object.freeze({ kind: 'invalid', reason: 'malformed-key' })
    }
    return Object.freeze({ kind: 'direct-url', shareUrl: parsed.href })
  }

  // Malformed URL-like inputs (e.g. "https://[bad") must not fall through as bare capability keys.
  if (trimmed.includes('://')) return Object.freeze({ kind: 'invalid', reason: 'invalid-url' })

  const normalizedKey = trimmed.startsWith('#') ? trimmed.slice(1).trim() : trimmed
  if (normalizedKey.length === 0) return Object.freeze({ kind: 'invalid', reason: 'empty-fragment' })
  if (isPortalFragment(`#${normalizedKey}`)) {
    return Object.freeze({ kind: 'invalid', reason: 'portal-fragment' })
  }
  if (!isValidSuite02CapabilityKeyFormat(normalizedKey)) {
    return Object.freeze({ kind: 'invalid', reason: 'malformed-key' })
  }
  return Object.freeze({ kind: 'bare-key', bareKeyInput: trimmed })
}

export function inspectLocation(href: string): BrowserLocationCapture {
  const sanitized = new URL(href)
  const capabilityInput = capabilityUrlRejection(sanitized) === null ? href : null
  const diagnosticsRequested = requestsBrowserTrace(href)
  sanitized.searchParams.delete(TRACE_QUERY_PARAMETER)
  sanitized.hash = ''
  return Object.freeze({ capabilityInput, pageUrl: sanitized.href, diagnosticsRequested })
}

export function captureLocation(
  windowPort: LocationPort = window,
  options: LocationCaptureOptions = {},
): BrowserLocationCapture {
  const input = windowPort.location.href
  const inspected = inspectLocation(input)
  const sanitized = new URL(input)
  const hasDiagnosticsParameter = sanitized.searchParams.has(TRACE_QUERY_PARAMETER)
  if (hasDiagnosticsParameter) sanitized.searchParams.delete(TRACE_QUERY_PARAMETER)
  if (inspected.capabilityInput !== null) sanitized.hash = ''
  if (inspected.capabilityInput !== null || hasDiagnosticsParameter) {
    // Consume activation with the credentials so reload neither re-enables a stopped
    // capture nor renews its deadline. Portal anchors retain their navigation meaning.
    windowPort.history.replaceState(windowPort.history.state, '', sanitized)
  }
  if (inspected.capabilityInput !== null) {
    try {
      options.onSecurityMilestone?.('location-cleared')
    } catch {
      // Observers cannot prevent the captured capability from reaching its owner.
    }
  }
  return inspected
}

function subscribeLocationEvents(
  windowPort: LocationEventsPort,
  onHashChange: () => void,
  onPersistedPageShow: () => void,
): () => void {
  const onPageShow = (event: PageTransitionEvent) => {
    // Initial non-persisted pageshow fires after startup has already handled the document URL.
    if (event.persisted) onPersistedPageShow()
  }
  windowPort.addEventListener('hashchange', onHashChange)
  windowPort.addEventListener('pageshow', onPageShow)
  return () => {
    windowPort.removeEventListener('hashchange', onHashChange)
    windowPort.removeEventListener('pageshow', onPageShow)
  }
}

/** One document owns its listener even when React remounts or the page enters bfcache. */
export function observeLocation(
  windowPort: LocationEventsPort,
  accept: (captured: BrowserLocationCapture) => void,
  onIdleNavigation?: () => void,
): () => void {
  const capture = () => {
    // Queued hashchange events may describe a URL already replaced by a newer link.
    const captured = captureLocation(windowPort)
    if (captured.capabilityInput !== null || captured.diagnosticsRequested) accept(captured)
    else onIdleNavigation?.()
  }
  return subscribeLocationEvents(windowPort, capture, capture)
}

/** Observe share-link changes without erasing fragments needed by an external browser handoff. */
export function observeExternalHandoffLocation(
  windowPort: LocationEventsPort,
  accept: (inspected: BrowserLocationCapture) => void,
): () => void {
  let persistedHiddenHref: string | null = null
  const onPageHide = (event: PageTransitionEvent) => {
    if (event.persisted) persistedHiddenHref = windowPort.location.href
  }
  const stopLocationEvents = subscribeLocationEvents(
    windowPort,
    () => {
      persistedHiddenHref = null
      accept(inspectLocation(windowPort.location.href))
    },
    () => {
      const hiddenHref = persistedHiddenHref
      persistedHiddenHref = null
      const href = windowPort.location.href
      // Restoring the frozen URL from bfcache is not a navigation; re-inspecting it would
      // discard a cross-origin submitReceive handoff whose location stayed on the portal.
      if (hiddenHref !== null && href === hiddenHref) return
      accept(inspectLocation(href))
    },
  )
  windowPort.addEventListener('pagehide', onPageHide)
  return () => {
    windowPort.removeEventListener('pagehide', onPageHide)
    stopLocationEvents()
  }
}
