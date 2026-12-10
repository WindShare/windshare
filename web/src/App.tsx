import { lazy, Suspense, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { DetailSheet } from './ui/controls/DetailSheet'
import { RouteErrorBoundary } from './ui/controls/RouteErrorBoundary'
import { isDonatePathname } from './ui/donate/route'
import { shellCopy } from './ui/locales/shell'
import { OpenInBrowserView } from './ui/open-in-browser/OpenInBrowserView'
import { PortalApp } from './ui/portal/PortalApp'
import { PortalIcon } from './ui/portal/PortalIcon'
import { usePortalCopy } from './ui/portal/locales/use-portal-copy'
import { useCopy } from './ui/preferences/use-preferences'
import { ReceiverIcon } from './ui/receiver-presentation/ReceiverIcon'
import { AppShell } from './ui/shell/AppShell'
import { beginConnectingMotion, resetConnectingMotion } from './ui/shell/connecting-motion'
import { FocusedStatusCard } from './ui/shell/FocusedStage'
import type { DocumentOwner, DocumentSnapshot } from './document/owner'

const DonatePage = lazy(() => import('./ui/donate/DonatePage'))
const ShareRecoveryView = lazy(() => import('./ui/capability/ShareRecoveryView').then(module => ({
  default: module.ShareRecoveryView,
})))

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
  if (snapshot.view === 'receiver' && snapshot.runtime !== null) {
    return <snapshot.runtime.View
      downloadsOpen={snapshot.downloadsOpen}
      onDownloadsOpenChange={owner.setDownloadsOpen}
    />
  }
  if (snapshot.view === 'opening') {
    return <OpeningView
      owner={owner}
      snapshot={snapshot}
      downloads={<DocumentDownloads owner={owner} snapshot={snapshot} iconVariant="shell" />}
    />
  }
  if (snapshot.view === 'share-recovery') {
    const downloads = <DocumentDownloads owner={owner} snapshot={snapshot} iconVariant="shell" />
    return <RouteErrorBoundary
      fallback={<ShareRecoveryLoadFallback />}
      onError={error => console.error({ event: 'share_recovery_route_load_failed', error })}
    >
      <Suspense fallback={<AppShell className="share-recovery-surface" trailingActions={downloads} />}>
        <ShareRecoveryView controller={owner} downloads={downloads} />
      </Suspense>
    </RouteErrorBoundary>
  }
  return <PortalApp controller={owner} downloads={<DocumentDownloads owner={owner} snapshot={snapshot} />} />
}

function OpeningView({
  owner,
  snapshot,
  downloads,
}: {
  readonly owner: DocumentOwner
  readonly snapshot: DocumentSnapshot
  readonly downloads: ReactNode
}) {
  const t = useCopy(shellCopy)
  const failed = snapshot.failed
  const [motionDelayMs] = useState(() => (failed ? 0 : beginConnectingMotion()))

  useEffect(() => {
    if (failed) resetConnectingMotion()
    else beginConnectingMotion()
  }, [failed])

  const handleCancel = () => {
    resetConnectingMotion()
    owner.cancelOpening()
  }

  const footer = (
    <span className="privacy-badge">
      <ReceiverIcon name="lock" />
      <span>{t.encrypted}</span>
    </span>
  )

  return <AppShell trailingActions={downloads}>
    {failed ? (
      <FocusedStatusCard
        variant="status"
        tone="error"
        announcement="alert-subtitle"
        icon="alert"
        title={t.openFailedTitle}
        subtitle={t.openFailedDetail}
        statusKey="alert"
        actionsLayout="pair"
        actions={<>
          <button className="primary-action" type="button" onClick={() => owner.retry()}>
            <ReceiverIcon name="refresh" />
            <span>{t.retry}</span>
          </button>
          <button className="connecting-secondary-action" type="button" onClick={handleCancel}>
            {t.cancel}
          </button>
        </>}
        footer={footer}
      />
    ) : (
      <FocusedStatusCard
        variant="connecting"
        tone="connecting"
        activeMotion
        motionDelayMs={motionDelayMs}
        preventPullRefresh
        icon="connection"
        title={t.openingShare}
        statusKey="status"
        actionsLayout="pair"
        actions={
          <button className="connecting-secondary-action" type="button" onClick={handleCancel}>
            {t.cancel}
          </button>
        }
        footer={footer}
      />
    )}
  </AppShell>
}

function RouteLoadFallback({ title, message }: { readonly title: string; readonly message: string }) {
  const t = useCopy(shellCopy)
  // Reloading fetches fresh HTML and asset hashes so both transient chunk errors
  // and post-deploy stale chunk URLs recover without hitting React.lazy's rejected cache.
  return <AppShell>
    <FocusedStatusCard
      variant="status"
      tone="error"
      announcement="alert-subtitle"
      icon="alert"
      title={title}
      subtitle={message}
      actions={<button className="primary-action" type="button" onClick={() => window.location.reload()}>
        <ReceiverIcon name="refresh" />
        <span>{t.reload}</span>
      </button>}
    />
  </AppShell>
}

function DonateLoadFallback() {
  const t = useCopy(shellCopy)
  return <RouteLoadFallback title={t.donateTitle} message={t.donateLoadFailed} />
}

function ShareRecoveryLoadFallback() {
  const t = useCopy(shellCopy)
  return <RouteLoadFallback title={t.recoveryTitle} message={t.recoveryLoadFailed} />
}

function StartupStatus({ owner, snapshot }: { readonly owner: DocumentOwner; readonly snapshot: DocumentSnapshot }) {
  const t = useCopy(shellCopy)
  return snapshot.failed ? <div role="alert">
    <p>{t.openFailed}</p>
    <button className="primary-action" type="button" onClick={() => owner.retry()}>{t.retry}</button>
  </div> : <p role="status">{t.loading}</p>
}

function DocumentDownloads({
  owner,
  snapshot,
  iconVariant = 'portal',
}: {
  readonly owner: DocumentOwner
  readonly snapshot: DocumentSnapshot
  readonly iconVariant?: 'portal' | 'shell'
}) {
  const shell = useCopy(shellCopy)
  const t = usePortalCopy()
  const invoker = useRef<HTMLButtonElement>(null)
  if (snapshot.runtime !== null) return <snapshot.runtime.Downloads open={snapshot.downloadsOpen} onOpenChange={owner.setDownloadsOpen}
    entryLabel={t.downloads} entryDescription={t.downloadsDescription} />
  return <>
    <button ref={invoker} className="downloads-entry" type="button" onClick={() => owner.setDownloadsOpen(true)}>
      {iconVariant === 'shell' ? <ReceiverIcon name="download" /> : <PortalIcon name="download" />}{t.downloads}
    </button>
    {snapshot.downloadsOpen && <DetailSheet title={t.downloads} onClose={() => owner.setDownloadsOpen(false)}
      returnFocus={invoker} returnLabel={shell.closeDownloads}>
      <StartupStatus owner={owner} snapshot={snapshot} />
    </DetailSheet>}
  </>
}
