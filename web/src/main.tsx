import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import {
  captureLocation,
  inspectLocation,
  observeExternalHandoffLocation,
  observeLocation,
} from './ui/capability/location'
import { createPendingJoinStore } from './ui/capability/pending-join'
import { initializeBrowserPreferences } from './ui/preferences/browser'
import { BrowserCapabilityIntake } from './ui/capability/intake'
import { createDocumentDiagnostics } from './document/diagnostics'
import { detectInAppBrowser, syncHandoffLocation } from './document/in-app-browser'
import { DocumentOwner } from './document/owner'
import { DiagnosticsProvider } from './ui/diagnostics/DiagnosticsProvider'
import App from './App'
import './index.css'

const inAppBrowser = detectInAppBrowser(window.navigator.userAgent)
// Normal browsers consume and erase the capability before touching fallible storage.
// Restricted in-app browsers keep window.location intact so native "Open in Browser" carries the fragment.
const initial = inAppBrowser === null
  ? captureLocation(window)
  : inspectLocation(window.location.href)
const pendingJoin = inAppBrowser === null
  ? createPendingJoinStore(() => window.sessionStorage)
  : undefined
const startupLocation = initial.capabilityInput === null && pendingJoin !== undefined
  ? (() => {
      const restored = pendingJoin.restore(initial.pageUrl)
      return restored === null
        ? initial
        : Object.freeze({ ...initial, capabilityInput: restored, restoredFromReload: true })
    })()
  : initial
initializeBrowserPreferences()
const diagnostics = createDocumentDiagnostics(window, initial.pageUrl)
const intake = new BrowserCapabilityIntake(() => diagnostics.runtime.enableFromLink())
const owner = new DocumentOwner({
  pageUrl: initial.pageUrl,
  inAppBrowser,
  ...(pendingJoin === undefined ? {} : { pendingJoin }),
  prepareHandoffUrl: shareUrl => syncHandoffLocation(window, shareUrl),
  load: () => import('./document/receiver-runtime').then(module => () =>
    module.createReceiverRuntime(window, diagnostics, initial.pageUrl, pendingJoin)),
  acceptDiagnostics: location => intake.accept(location),
  record: event => {
    performance.mark(`windshare:startup:${event.attempt}:${event.transition}`)
    if (event.transition === 'handoff' && inAppBrowser !== null) {
      console.info({
        event: 'in_app_browser_handoff',
        app: inAppBrowser.app,
        platform: inAppBrowser.platform,
        ...(event.handoffResolution === undefined ? {} : { resolution: event.handoffResolution }),
      })
    }
    if (event.transition === 'handoff-rejected' && inAppBrowser !== null) {
      console.info({
        event: 'in_app_browser_handoff_rejected',
        app: inAppBrowser.app,
        platform: inAppBrowser.platform,
        intentId: event.intentId,
        ...(event.handoffRejection === undefined ? {} : { reason: event.handoffRejection }),
      })
    }
    if (event.transition === 'handoff-failed' && inAppBrowser !== null) {
      console.error({
        event: 'in_app_browser_handoff_failed',
        app: inAppBrowser.app,
        platform: inAppBrowser.platform,
        intentId: event.intentId,
        ...(event.handoffFailure === undefined ? {} : { reason: event.handoffFailure }),
        ...(event.error === undefined ? {} : { error: event.error }),
      })
    }
    if (event.transition === 'failed') console.error({ event: 'document_runtime', ...event })
  },
})
const stopLocation = inAppBrowser === null
  ? observeLocation(window, location => owner.openLocation(location))
  : observeExternalHandoffLocation(window, location => owner.openLocation(location))
owner.openLocation(startupLocation)
window.addEventListener('pagehide', event => {
  if (event.persisted) return
  stopLocation()
  void owner.dispose().catch(() => undefined).finally(() => diagnostics.dispose())
})
createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <DiagnosticsProvider runtime={diagnostics.runtime} delivery={diagnostics.delivery}>
      <App owner={owner} />
    </DiagnosticsProvider>
  </StrictMode>,
)
