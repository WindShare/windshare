import { useContext, useEffect, useState, useSyncExternalStore } from 'react'
import type { ReceiverController } from '../controller'
import { AppIcon } from '../controls/AppIcon'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { receiverCopy } from '../locales/receiver'
import type { ReceiverConnection } from '../model'
import { useCopy } from '../preferences/use-preferences'
import { ConnectingMotionContext } from '../shell/connecting-motion'
import { FocusedStatusCard } from '../shell/FocusedStage'
import { useCountdownSeconds } from './countdown'
import {
  INITIAL_JOIN_CARD_ROUND,
  joiningCountdownTargets,
  presentInitialJoinCard,
  reconcileInitialJoinCardRound,
  type InitialJoinCardRoundState,
  type InitialJoinStatusPill,
} from './initial-join-presentation'
import './initial-join.css'

const SLOW_JOIN_REVEAL_MS = 4_000

function subscribeOnline(listener: () => void): () => void {
  if (typeof window === 'undefined') return () => undefined
  window.addEventListener('online', listener)
  window.addEventListener('offline', listener)
  return () => {
    window.removeEventListener('online', listener)
    window.removeEventListener('offline', listener)
  }
}

function readOnline(): boolean {
  return typeof navigator === 'undefined' ? true : navigator.onLine
}

function InitialJoinStatusPillView({ pill }: { readonly pill: InitialJoinStatusPill }) {
  if (pill.kind === 'countdown') {
    return <p className="initial-join-status-pill" data-kind="countdown" role="timer" aria-live="off">
      <AppIcon name="clock" />
      <span>{pill.label}</span>
    </p>
  }
  return <p className="initial-join-status-pill" data-kind="probing">
    <AppIcon name="refresh" />
    <span>{pill.label}</span>
  </p>
}

function InitialJoinFooter({
  encryptedLabel,
  diagnosticsLabel,
  refreshReassurance,
  showDiagnostics,
  onOpenDetails,
}: {
  readonly encryptedLabel: string
  readonly diagnosticsLabel: string
  readonly refreshReassurance: string | null
  readonly showDiagnostics: boolean
  readonly onOpenDetails: (element: HTMLButtonElement) => void
}) {
  const encryptionButton = (
    <button
      className="initial-join-encryption-pill"
      type="button"
      onClick={event => onOpenDetails(event.currentTarget)}
    >
      <AppIcon name="lock" />
      <span>{encryptedLabel}</span>
    </button>
  )

  if (showDiagnostics && refreshReassurance !== null) {
    // Keep interactive links on one dot-delimited row and stack reassurance underneath
    // so continuous waiting never wraps a dangling separator dot across lines.
    return <>
      <div className="focused-footer-links">
        {encryptionButton}
        <span className="focused-footer-dot" aria-hidden="true" />
        <DiagnosticsEntry label={diagnosticsLabel} />
      </div>
      <span className="initial-join-reassurance initial-join-reassurance-stacked">{refreshReassurance}</span>
    </>
  }

  return <>
    {encryptionButton}
    {refreshReassurance !== null && <>
      <span className="focused-footer-dot" aria-hidden="true" />
      <span className="initial-join-reassurance">{refreshReassurance}</span>
    </>}
    {showDiagnostics && <>
      <span className="focused-footer-dot" aria-hidden="true" />
      <DiagnosticsEntry label={diagnosticsLabel} />
    </>}
  </>
}

export function InitialJoinCard({
  connection,
  controller,
  onOpenDetails,
}: {
  readonly connection: ReceiverConnection
  readonly controller: ReceiverController
  readonly onOpenDetails: (element: HTMLButtonElement) => void
}) {
  const t = useCopy(receiverCopy).connection
  const online = useSyncExternalStore(subscribeOnline, readOnline, () => true)
  const connectingMotion = useContext(ConnectingMotionContext)
  const [motionDelayMs] = useState(() => connectingMotion?.readDelayMs() ?? 0)
  const [roundState, setRoundState] = useState<InitialJoinCardRoundState>(() =>
    reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, connection),
  )
  const reconciledRound = reconcileInitialJoinCardRound(roundState, connection)
  if (reconciledRound !== roundState) {
    setRoundState(reconciledRound)
  }

  const { paused, round, slowElapsed, retryEngaged } = reconciledRound
  const calmTimerActive = (connection.kind === 'idle' || connection.kind === 'connected') && !paused && !retryEngaged
  useEffect(() => {
    if (!calmTimerActive || slowElapsed) return
    const timer = window.setTimeout(() => {
      setRoundState(current => (current.round === round ? { ...current, slowElapsed: true } : current))
    }, SLOW_JOIN_REVEAL_MS)
    return () => window.clearTimeout(timer)
  }, [calmTimerActive, round, slowElapsed])

  const { nextAttemptAt, cooldownUntil } = joiningCountdownTargets(connection)
  const retrySeconds = useCountdownSeconds(nextAttemptAt)
  const cooldownSeconds = useCountdownSeconds(cooldownUntil)

  const model = presentInitialJoinCard({
    connection,
    online,
    slowElapsed,
    retryEngaged,
    retrySeconds,
    cooldownSeconds,
    t,
  })

  return <FocusedStatusCard
    variant="connecting"
    tone={model.tone}
    activeMotion={model.activeMotion}
    motionDelayMs={motionDelayMs}
    preventPullRefresh={model.preventPullRefresh}
    icon={model.icon}
    title={model.title}
    subtitle={model.subtitle}
    body={<>
      {model.statusPill !== null && <InitialJoinStatusPillView pill={model.statusPill} />}
      {model.offlineNotice !== null && (
        <p className="initial-join-offline-notice" role="status">
          <AppIcon name="wifi-off" />
          <span>{model.offlineNotice}</span>
        </p>
      )}
    </>}
    actionsLayout={model.showContinueWaiting ? 'triple' : 'pair'}
    actions={<>
      {model.reconnect !== null && (
        <button
          type="button"
          className={model.reconnect.emphasis === 'primary' ? 'primary-action' : 'focused-secondary-action'}
          disabled={model.reconnect.disabled}
          onClick={() => controller.requestReconnect()}
        >
          {model.reconnect.showIcon && <AppIcon name="refresh" />}
          <span>{model.reconnect.label}</span>
        </button>
      )}
      {model.showContinueWaiting && (
        <button type="button" className="focused-secondary-action" onClick={() => controller.continueJoinWaiting()}>
          {t.continueWaiting}
        </button>
      )}
      <button
        type="button"
        className={model.showContinueWaiting ? 'quiet-action initial-join-cancel' : 'focused-secondary-action'}
        onClick={() => controller.cancelJoin()}
      >
        {t.cancel}
      </button>
    </>}
    footer={<InitialJoinFooter
      encryptedLabel={t.encrypted}
      diagnosticsLabel={t.exportDiagnostics}
      refreshReassurance={model.refreshReassurance}
      showDiagnostics={model.showDiagnostics}
      onOpenDetails={onOpenDetails}
    />}
  />
}
