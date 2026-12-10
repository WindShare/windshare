import {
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

/** Single source of truth separating share-capability URLs from reserved routes and portal anchors. */
export function capabilityUrlRejection(url: URL): CapabilityUrlRejection | null {
  if (isDonatePathname(url.pathname)) return 'donate-route'
  if (url.hash.length <= 1) return 'empty-fragment'
  if (isPortalFragment(url.hash)) return 'portal-fragment'
  return null
}

/** True when `href` addresses a share ID route (e.g. a split-key bare link or post-erase reload). */
export function isShareRouteUrl(href: string): boolean {
  try {
    const url = new URL(href)
    return !isDonatePathname(url.pathname) && hasSuite02ShareIdPathSegment(url.pathname)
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
 * Fast, crypto-free syntax check for interactive form submissions so typos and
 * incomplete pastes fail inline before loading the receiver runtime. Matches
 * in-app handoff classification: full http(s) URLs with a share fragment proceed
 * to runtime verification (preserving `?trace=1` diagnostic links), while bare
 * inputs must match Suite-02 capability key syntax.
 */
export function isValidCapabilitySubmission(input: string): boolean {
  const trimmed = input.trim()
  if (trimmed.length === 0 || trimmed.includes('\\')) return false
  const parsed = tryParseUrl(trimmed)
  if (parsed !== null) {
    return (
      (parsed.protocol === 'http:' || parsed.protocol === 'https:') &&
      parsed.host.length > 0 &&
      capabilityUrlRejection(parsed) === null
    )
  }
  if (trimmed.includes('://')) return false
  const normalizedKey = trimmed.startsWith('#') ? trimmed.slice(1).trim() : trimmed
  if (normalizedKey.length === 0 || isPortalFragment(`#${normalizedKey}`)) return false
  return isValidSuite02CapabilityKeyFormat(normalizedKey)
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
): () => void {
  const capture = () => {
    // Queued hashchange events may describe a URL already replaced by a newer link.
    const captured = captureLocation(windowPort)
    if (captured.capabilityInput !== null || captured.diagnosticsRequested) accept(captured)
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
      // discard a cross-origin submitKey handoff whose location stayed on the portal.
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
