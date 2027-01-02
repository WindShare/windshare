import { lazy, Suspense, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { AppIcon } from './ui/controls/AppIcon'
import { DetailSheet } from './ui/controls/DetailSheet'
import { RouteErrorBoundary } from './ui/controls/RouteErrorBoundary'
import { isDonatePathname } from './ui/donate/route'
import { shellCopy } from './ui/locales/shell'
import { keyInputCopy } from './ui/locales/key-input'
import { OpenInBrowserView } from './ui/open-in-browser/OpenInBrowserView'
import { PortalApp } from './ui/portal/PortalApp'
import { PortalIcon } from './ui/portal/PortalIcon'
import { usePortalCopy } from './ui/portal/locales/use-portal-copy'
import { useCopy } from './ui/preferences/use-preferences'
import { AppShell } from './ui/shell/AppShell'
import {
  ConnectingMotionContext,
  createConnectingMotionHandoff,
  type ConnectingMotionHandoff,
} from './ui/shell/connecting-motion'
import { FocusedStatusCard } from './ui/shell/FocusedStage'
import type { DocumentOwner, DocumentSnapshot } from './document/owner'

const DonatePage = lazy(() => import('./ui/donate/DonatePage'))
const PickupPage = lazy(() => import('./ui/capability/PickupPage'))
const ShareRecoveryView = lazy(() => import('./ui/capability/ShareRecoveryView').then(module => ({
  default: module.ShareRecoveryView,
})))

function renderDocumentView(
  owner: DocumentOwner,
  snapshot: DocumentSnapshot,
  connectingMotion: ConnectingMotionHandoff,
  isDonateRoute: boolean,
  onEndAccess: (cleanup?: () => Promise<void>) => void,
): ReactNode {
  if (isDonateRoute) {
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
      entry={owner.entry}
      onEndAccess={onEndAccess}
      downloadsOpen={snapshot.downloadsOpen}
      onDownloadsOpenChange={owner.setDownloadsOpen}
    />
  }
  if (snapshot.view === 'opening') {
    return <OpeningView
      owner={owner}
      snapshot={snapshot}
      connectingMotion={connectingMotion}
      downloads={<DocumentDownloads owner={owner} snapshot={snapshot} iconVariant="shell" />}
    />
  }
  if (snapshot.view === 'pickup') {
    return <RouteErrorBoundary
      fallback={<ShareRecoveryLoadFallback pickup />}
      onError={error => console.error({ event: 'pickup_route_load_failed', error })}
    >
      <Suspense fallback={<AppShell />}><PickupPage controller={owner} /></Suspense>
    </RouteErrorBoundary>
  }
  if (snapshot.view === 'share-recovery' && snapshot.recoveryReason !== null) {
    const downloads = <DocumentDownloads owner={owner} snapshot={snapshot} iconVariant="shell" />
    return <RouteErrorBoundary
      fallback={<ShareRecoveryLoadFallback />}
      onError={error => console.error({ event: 'share_recovery_route_load_failed', error })}
    >
      <Suspense fallback={<AppShell className="share-recovery-surface" trailingActions={downloads} />}>
        <ShareRecoveryView controller={owner} downloads={downloads} reason={snapshot.recoveryReason} />
      </Suspense>
    </RouteErrorBoundary>
  }
  return <PortalApp controller={owner} downloads={<DocumentDownloads owner={owner} snapshot={snapshot} />} />
}

export default function App({ owner }: { readonly owner: DocumentOwner }) {
  const snapshot = useSyncExternalStore(owner.subscribe, owner.getSnapshot, owner.getSnapshot)
  const [connectingMotion] = useState(() => createConnectingMotionHandoff())
  const [cleanupFailed, setCleanupFailed] = useState(false)
  const onEndAccess = (cleanup?: () => Promise<void>) => {
    void owner.endAccess(cleanup).catch(() => setCleanupFailed(true))
  }
  const isDonateRoute = typeof window !== 'undefined' && isDonatePathname(window.location.pathname)
  const activeOpening = !isDonateRoute && snapshot.view === 'opening' && !snapshot.failed

  useEffect(() => {
    // Clear the handoff after commit whenever leaving active opening so InitialJoinCard
    // reads the phase during its mount render (including StrictMode double-renders) first.
    if (!activeOpening) connectingMotion.reset()
  }, [activeOpening, connectingMotion])

  return <ConnectingMotionContext value={connectingMotion}>
    {renderDocumentView(owner, snapshot, connectingMotion, isDonateRoute, onEndAccess)}
    {cleanupFailed && <CleanupFailure onDismiss={() => setCleanupFailed(false)} />}
  </ConnectingMotionContext>
}

function CleanupFailure({ onDismiss }: { readonly onDismiss: () => void }) {
  const shell = useCopy(shellCopy)
  return <div role="alert" className="cleanup-failure">
    <span>{shell.cleanupFailed}</span>
    <button type="button" onClick={onDismiss}>{shell.dismiss}</button>
  </div>
}

function OpeningConnectingCard({
  connectingMotion,
  title,
  cancelLabel,
  footer,
  onCancel,
}: {
  readonly connectingMotion: ConnectingMotionHandoff
  readonly title: string
  readonly cancelLabel: string
  readonly footer: ReactNode
  readonly onCancel: () => void
}) {
  const [motionDelayMs] = useState(() => connectingMotion.begin())

  return <FocusedStatusCard
    variant="connecting"
    tone="connecting"
    activeMotion
    motionDelayMs={motionDelayMs}
    preventPullRefresh
    icon="connection"
    title={title}
    actionsLayout="pair"
    actions={
      <button className="focused-secondary-action" type="button" onClick={onCancel}>
        {cancelLabel}
      </button>
    }
    footer={footer}
  />
}

function OpeningView({
  owner,
  snapshot,
  connectingMotion,
  downloads,
}: {
  readonly owner: DocumentOwner
  readonly snapshot: DocumentSnapshot
  readonly connectingMotion: ConnectingMotionHandoff
  readonly downloads: ReactNode
}) {
  const t = useCopy(shellCopy)
  const failed = snapshot.failed

  const footer = (
    <span className="privacy-badge">
      <AppIcon name="lock" />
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
        actionsLayout="pair"
        actions={<>
          <button className="primary-action" type="button" onClick={() => owner.retry()}>
            <AppIcon name="refresh" />
            <span>{t.retry}</span>
          </button>
          <button className="focused-secondary-action" type="button" onClick={() => owner.cancelOpening()}>
            {t.cancel}
          </button>
        </>}
        footer={footer}
      />
    ) : (
      <OpeningConnectingCard
        connectingMotion={connectingMotion}
        title={t.openingShare}
        cancelLabel={t.cancel}
        footer={footer}
        onCancel={() => owner.cancelOpening()}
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
        <AppIcon name="refresh" />
        <span>{t.reload}</span>
      </button>}
    />
  </AppShell>
}

function DonateLoadFallback() {
  const t = useCopy(shellCopy)
  return <RouteLoadFallback title={t.donateTitle} message={t.donateLoadFailed} />
}

function ShareRecoveryLoadFallback({ pickup = false }: { readonly pickup?: boolean }) {
  const t = useCopy(shellCopy)
  const input = useCopy(keyInputCopy)
  return <RouteLoadFallback title={pickup ? input.pickupTitle : t.recoveryTitle} message={t.recoveryLoadFailed} />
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
      {iconVariant === 'shell' ? <AppIcon name="download" /> : <PortalIcon name="download" />}{t.downloads}
    </button>
    {snapshot.downloadsOpen && <DetailSheet title={t.downloads} onClose={() => owner.setDownloadsOpen(false)}
      returnFocus={invoker} returnLabel={shell.closeDownloads}>
      <StartupStatus owner={owner} snapshot={snapshot} />
    </DetailSheet>}
  </>
}
