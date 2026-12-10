import { FailureNotice } from '../controls/FailureNotice'
import { shellCopy } from '../locales/shell'
import { receiverCopy } from '../locales/receiver'
import { usePreferences } from '../preferences/use-preferences'
import { useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import type { ReceiverController } from '../controller'
import { initialJoinStatus, receiverStatus, shareConnectionLabel } from '../experience/share-presentation'
import { ConnectionDetails } from '../experience/ConnectionDetails'
import { ConnectionRecovery } from '../connection/ConnectionRecovery'
import { InitialJoinCard } from '../connection/InitialJoinCard'
import { InitialJoinFailureCard } from '../connection/InitialJoinFailureCard'
import { connectedChannelCount } from '../connection/path-presentation'
import { DetailSheet } from '../controls/DetailSheet'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { ReceiverIcon } from './ReceiverIcon'
import { resetConnectingMotion } from '../shell/connecting-motion'

export function ReceiverHeading({ controller, actions }: {
  readonly controller: ReceiverController
  readonly actions?: ReactNode
}) {
  const { language } = usePreferences()
  const shell = shellCopy[language]
  const t = receiverCopy[language].connection
  const source = controller.presentation.connection
  const browsing = controller.presentation.browsing
  const snapshot = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  const { share } = useSyncExternalStore(browsing.subscribe, browsing.getSnapshot, browsing.getSnapshot)
  const [details, setDetails] = useState(false)
  const invoker = useRef<HTMLButtonElement>(null)
  const label = shareConnectionLabel(snapshot.connection, snapshot.phase, snapshot.status, t)
  const openDetails = (element: HTMLButtonElement) => {
    invoker.current = element
    controller.recordExperienceIntent('open-connection-details')
    setDetails(true)
  }
  const closeDetails = () => { controller.recordExperienceIntent('close-details'); setDetails(false) }
  const join = snapshot.connection.kind === 'idle' ? snapshot.connection.join : undefined
  const joinSessionId = snapshot.connection.kind === 'idle' ? snapshot.connection.joinSessionId : undefined
  const isInitialJoining = share === null && snapshot.phase === 'joining'
  const isInitialJoinFailure = share === null && snapshot.phase === 'failed' && snapshot.error !== null
  const isFocusedStage = isInitialJoining || isInitialJoinFailure
  useEffect(() => {
    if (!isInitialJoining) resetConnectingMotion()
  }, [isInitialJoining])
  const title = share?.name ?? shell.sharedFiles
  const replacementNotice = share !== null && (
    snapshot.status === 'replacement-selected' ||
    (typeof snapshot.status === 'object' && snapshot.status !== null)
  )
    ? receiverStatus(snapshot.status, t)
    : null
  return <>
    {!isFocusedStage && <div className="share-hero">
      <div className="share-heading">
        <h1 title={title}>{title}</h1>
        <div className="share-metadata">
          <button className={`connection-status connection-${snapshot.connection.kind}`} type="button" onClick={event => openDetails(event.currentTarget)}>
            <span className="connection-dot" aria-hidden="true" />
            <span>{label}</span>
            {snapshot.pathActivity.lanes.length > 0 && <span className="connection-channels">· {connectedChannelCount(snapshot.pathActivity, t)}</span>}
          </button>
          <button className="encryption-note" type="button" onClick={event => openDetails(event.currentTarget)}>
            <ReceiverIcon name="lock" />{t.encrypted}
          </button>
        </div>
      </div>
      {actions}
    </div>}
    {replacementNotice !== null && <p className="share-status-notice" role="status">{replacementNotice}</p>}
    {!isInitialJoinFailure && snapshot.error !== null && <div className="share-error" role="alert"><FailureNotice failure={snapshot.error} context="action" /><DiagnosticsEntry label={t.exportDiagnostics} /></div>}
    {isInitialJoining && <InitialJoinCard
      key={joinSessionId}
      status={join ? initialJoinStatus(join, t) : receiverStatus(snapshot.status, t)}
      join={join}
      controller={controller}
      onOpenDetails={openDetails}
    />}
    {isInitialJoinFailure && <InitialJoinFailureCard
      failure={snapshot.error}
      onEnterAnotherLink={() => controller.dismissJoinFailure()}
    />}
    {snapshot.connection.kind === 'reconnecting' && <ConnectionRecovery activity={snapshot.connection.activity} retry={() => controller.requestReconnect()} />}
    {details && <DetailSheet title={t.encryptionAndConnection} onClose={closeDetails} returnFocus={invoker}>
      <ConnectionDetails status={label} path={snapshot.pathActivity} />
    </DetailSheet>}
  </>
}
