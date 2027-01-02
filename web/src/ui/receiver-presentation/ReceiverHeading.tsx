import { useSyncExternalStore, type ReactNode } from 'react'
import { ConnectionRecovery } from '../connection/ConnectionRecovery'
import { connectedChannelCount } from '../connection/path-presentation'
import type { ReceiverController } from '../controller'
import { AppIcon } from '../controls/AppIcon'
import { FailureNotice } from '../controls/FailureNotice'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { replacementStatusLabel, shareConnectionLabel } from '../experience/share-presentation'
import { receiverCopy } from '../locales/receiver'
import { shellCopy } from '../locales/shell'
import { usePreferences } from '../preferences/use-preferences'

export function ReceiverHeading({ controller, actions, onOpenDetails }: {
  readonly controller: ReceiverController
  readonly actions?: ReactNode
  readonly onOpenDetails: (element: HTMLButtonElement) => void
}) {
  const { language } = usePreferences()
  const shell = shellCopy[language]
  const t = receiverCopy[language].connection
  const source = controller.presentation.connection
  const browsing = controller.presentation.browsing
  const snapshot = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  const { share, breadcrumbs } = useSyncExternalStore(browsing.subscribe, browsing.getSnapshot, browsing.getSnapshot)
  const label = shareConnectionLabel(snapshot.connection, snapshot.phase, t)
  const title = share?.name ?? shell.sharedFiles
  const replacementNotice = share !== null && snapshot.replacementStatus !== null
    ? replacementStatusLabel(snapshot.replacementStatus, t)
    : null
  return <>
    <div className="share-hero">
      <div className="share-heading">
        <h1 title={title}>{title}</h1>
        <div className="share-metadata">
          <button className={`connection-status connection-${snapshot.connection.kind}`} type="button" onClick={event => onOpenDetails(event.currentTarget)}>
            <span className="connection-dot" aria-hidden="true" />
            <span>{label}</span>
            {snapshot.pathActivity.lanes.length > 0 && <span className="connection-channels">· {connectedChannelCount(snapshot.pathActivity, t)}</span>}
          </button>
          <button className="encryption-note" type="button" onClick={event => onOpenDetails(event.currentTarget)}>
            <AppIcon name="lock" />{t.encrypted}
          </button>
        </div>
      </div>
      {actions}
    </div>
    {replacementNotice !== null && <p className="share-status-notice" role="status">{replacementNotice}</p>}
    {snapshot.error !== null && <div className="share-error" role="alert">
      <FailureNotice
        failure={snapshot.error}
        context="action"
        breadcrumbs={breadcrumbs}
        onRetrySave={attemptId => { controller.retrySave(attemptId) }}
      />
      {typeof snapshot.error === 'object' && snapshot.error.kind === 'share-switch-failed' && controller.canRetryJoin &&
        <button type="button" className="quiet-action" onClick={() => controller.retryJoin()}>{t.retryNow}</button>}
      <DiagnosticsEntry label={t.exportDiagnostics} />
    </div>}
    {snapshot.connection.kind === 'reconnecting' && <ConnectionRecovery activity={snapshot.connection.activity} retry={() => controller.requestReconnect()} />}
  </>
}
