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

export function inspectLocation(href: string): BrowserLocationCapture {
  const sanitized = new URL(href)
  const skipsCapabilityCapture = isDonatePathname(sanitized.pathname) || isPortalFragment(sanitized.hash)
  const capabilityInput = sanitized.hash.length > 1 && !skipsCapabilityCapture
    ? href : null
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

function subscribeLocationEvents(windowPort: LocationEventsPort, onChange: () => void): () => void {
  windowPort.addEventListener('hashchange', onChange)
  windowPort.addEventListener('pageshow', onChange)
  return () => {
    windowPort.removeEventListener('hashchange', onChange)
    windowPort.removeEventListener('pageshow', onChange)
  }
}

/** One document owns its listener even when React remounts or the page enters bfcache. */
export function observeLocation(
  windowPort: LocationEventsPort,
  accept: (captured: BrowserLocationCapture) => void,
): () => void {
  return subscribeLocationEvents(windowPort, () => {
    // Queued hashchange events may describe a URL already replaced by a newer link.
    const captured = captureLocation(windowPort)
    if (captured.capabilityInput !== null || captured.diagnosticsRequested) accept(captured)
  })
}

/** Observe share-link changes without erasing fragments needed by an external browser handoff. */
export function observeExternalHandoffLocation(
  windowPort: LocationEventsPort,
  accept: (inspected: BrowserLocationCapture) => void,
): () => void {
  return subscribeLocationEvents(windowPort, () => {
    accept(inspectLocation(windowPort.location.href))
  })
}
