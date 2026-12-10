import { lazy, Suspense, useRef, useSyncExternalStore } from 'react'
import { WindShareMark } from './ui/brand/WindShareMark'
import { ShareRecoveryView } from './ui/capability/ShareRecoveryView'
import { DetailSheet } from './ui/controls/DetailSheet'
import { RouteErrorBoundary } from './ui/controls/RouteErrorBoundary'
import { isDonatePathname } from './ui/donate/route'
import { shellCopy } from './ui/locales/shell'
import { OpenInBrowserView } from './ui/open-in-browser/OpenInBrowserView'
import { PortalApp } from './ui/portal/PortalApp'
import { PortalIcon } from './ui/portal/PortalIcon'
import { usePortalCopy } from './ui/portal/locales/use-portal-copy'
import { AppearanceToggle } from './ui/preferences/AppearanceToggle'
import { LanguageSelect } from './ui/preferences/LanguageSelect'
import { useCopy } from './ui/preferences/use-preferences'
import { ReceiverIcon } from './ui/receiver-presentation/ReceiverIcon'
import type { DocumentOwner, DocumentSnapshot } from './document/owner'
import './document/document.css'

const DonatePage = lazy(() => import('./ui/donate/DonatePage'))

export default function App({ owner }: { readonly owner: DocumentOwner }) {
  const snapshot = useSyncExternalStore(owner.subscribe, owner.getSnapshot, owner.getSnapshot)
  if (typeof window !== 'undefined' && isDonatePathname(window.location.pathname)) {
    return <RouteErrorBoundary
      fallback={<DonateLoadFallback />}
      onError={error => console.error({ event: 'donate_route_load_failed', error })}
    >
      <Suspense fallback={null}><DonatePage /></Suspense>
    </RouteErrorBoundary>
  }
  if (snapshot.view === 'open-in-browser' && snapshot.handoff !== null) {
    return <OpenInBrowserView handoff={snapshot.handoff} />
  }
  if (snapshot.view === 'receiver' && snapshot.runtime !== null) return <snapshot.runtime.View />
  if (snapshot.view === 'opening') return <OpeningView owner={owner} snapshot={snapshot} />
  if (snapshot.view === 'share-recovery') {
    return <ShareRecoveryView
      controller={owner}
      downloads={<DocumentDownloads owner={owner} snapshot={snapshot} />}
    />
  }
  return <PortalApp controller={owner} downloads={<DocumentDownloads owner={owner} snapshot={snapshot} />} />
}

function OpeningView({ owner, snapshot }: { readonly owner: DocumentOwner; readonly snapshot: DocumentSnapshot }) {
  const t = useCopy(shellCopy)
  const failed = snapshot.failed
  return <main className="receiver-shell receiver-content-pending">
    <header className="receiver-header">
      <div className="receiver-header-inner">
        <a className="brand" href="/" aria-label={t.home}>
          <WindShareMark size={32} />
          <span>WindShare</span>
        </a>
        <div className="receiver-header-actions">
          <LanguageSelect className="receiver-language" />
          <AppearanceToggle />
        </div>
      </div>
    </header>
    <div className="share-workspace">
      <section className="focused-stage" aria-label={t.openingShare}>
        <div
          className="connecting-card"
          data-tone={failed ? 'error' : 'connecting'}
          data-motion={failed ? 'calm' : 'active'}
        >
          {!failed && <div className="connecting-beam" aria-hidden="true" />}
          <div className="connecting-emblem" aria-hidden="true">
            <ReceiverIcon name={failed ? 'alert' : 'connection'} />
          </div>
          <h1 className="connecting-card-title">
            {t.openingShare}
          </h1>
          {/* Remount across status/alert so assistive technologies announce a fresh alert instead of an in-place role swap. */}
          {failed
            ? <p key="alert" className="connecting-card-subtitle" role="alert">{t.openFailed}</p>
            : <p key="status" className="connecting-card-subtitle" role="status">{t.openingNote}</p>}
          {failed && <div className="connecting-card-actions">
            <button className="primary-action" type="button" onClick={() => owner.retry()}>
              <ReceiverIcon name="refresh" />
              <span>{t.retry}</span>
            </button>
          </div>}
          <div className="connecting-card-footer">
            <span className="share-recovery-privacy">
              <ReceiverIcon name="lock" />
              <span>{t.recoveryEncrypted}</span>
            </span>
          </div>
        </div>
      </section>
    </div>
  </main>
}

function DonateLoadFallback() {
  const t = useCopy(shellCopy)
  // Reloading fetches fresh HTML and asset hashes so both transient chunk errors
  // and post-deploy stale chunk URLs recover without hitting React.lazy's rejected cache.
  return <main className="receiver-shell receiver-content-pending">
    <header className="receiver-header">
      <div className="receiver-header-inner">
        <a className="brand" href="/" aria-label={t.home}>
          <WindShareMark size={32} />
          <span>WindShare</span>
        </a>
        <div className="receiver-header-actions">
          <LanguageSelect className="receiver-language" />
          <AppearanceToggle />
        </div>
      </div>
    </header>
    <div className="share-workspace">
      <section className="focused-stage" aria-label={t.donateTitle}>
        <div className="connecting-card" data-tone="error" data-motion="calm">
          <div className="connecting-emblem" aria-hidden="true">
            <ReceiverIcon name="alert" />
          </div>
          <h1 className="connecting-card-title">{t.donateTitle}</h1>
          <p className="connecting-card-subtitle" role="alert">{t.donateLoadFailed}</p>
          <div className="connecting-card-actions">
            <button className="primary-action" type="button" onClick={() => window.location.reload()}>
              <ReceiverIcon name="refresh" />
              <span>{t.reload}</span>
            </button>
          </div>
        </div>
      </section>
    </div>
  </main>
}

function StartupStatus({ owner, snapshot }: { readonly owner: DocumentOwner; readonly snapshot: DocumentSnapshot }) {
  const t = useCopy(shellCopy)
  return snapshot.failed ? <div role="alert">
    <p>{t.openFailed}</p>
    <button className="primary-action" type="button" onClick={() => owner.retry()}>{t.retry}</button>
  </div> : <p role="status">{t.loading}</p>
}

function DocumentDownloads({ owner, snapshot }: { readonly owner: DocumentOwner; readonly snapshot: DocumentSnapshot }) {
  const shell = useCopy(shellCopy)
  const t = usePortalCopy()
  const invoker = useRef<HTMLButtonElement>(null)
  if (snapshot.runtime !== null) return <snapshot.runtime.Downloads open={snapshot.downloadsOpen} onOpenChange={owner.setDownloadsOpen}
    entryLabel={t.downloads} entryDescription={t.downloadsDescription} />
  return <>
    <button ref={invoker} className="downloads-entry" type="button" onClick={() => owner.setDownloadsOpen(true)}>
      <PortalIcon name="download" />{t.downloads}
    </button>
    {snapshot.downloadsOpen && <DetailSheet title={t.downloads} onClose={() => owner.setDownloadsOpen(false)}
      returnFocus={invoker} returnLabel={shell.closeDownloads}>
      <StartupStatus owner={owner} snapshot={snapshot} />
    </DetailSheet>}
  </>
}
