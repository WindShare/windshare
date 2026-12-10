import { useEffect, useState, useSyncExternalStore } from 'react'
import type { InitialJoinState } from '../../receiver/initial-join'
import type { ReceiverController } from '../controller'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { receiverCopy } from '../locales/receiver'
import { useCopy } from '../preferences/use-preferences'
import { ReceiverIcon } from '../receiver-presentation/ReceiverIcon'
import { readConnectingMotionDelayMs, resetConnectingMotion } from '../shell/connecting-motion'
import { FocusedStatusCard } from '../shell/FocusedStage'
import { useCountdownSeconds } from './countdown'
import {
  INITIAL_JOIN_CARD_ROUND,
  presentInitialJoinCard,
  reconcileInitialJoinCardRound,
  type InitialJoinCardRoundState,
  type InitialJoinStatusPill,
} from './initial-join-presentation'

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
    return <p className="connecting-card-status-pill" data-kind="countdown" role="timer" aria-live="off">
      <ReceiverIcon name="clock" />
      <span>{pill.label}</span>
    </p>
  }
  return <p className="connecting-card-status-pill" data-kind="probing">
    <ReceiverIcon name="refresh" />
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
      className="connecting-encryption-pill"
      type="button"
      onClick={event => onOpenDetails(event.currentTarget)}
    >
      <ReceiverIcon name="lock" />
      <span>{encryptedLabel}</span>
    </button>
  )

  if (showDiagnostics && refreshReassurance !== null) {
    // Keep interactive links on one dot-delimited row and stack reassurance underneath
    // so continuous waiting never wraps a dangling separator dot across lines.
    return <>
      <div className="connecting-footer-links">
        {encryptionButton}
        <span className="connecting-footer-dot" aria-hidden="true" />
        <DiagnosticsEntry label={diagnosticsLabel} />
      </div>
      <span className="connecting-reassurance connecting-reassurance-stacked">{refreshReassurance}</span>
    </>
  }

  return <>
    {encryptionButton}
    {refreshReassurance !== null && <>
      <span className="connecting-footer-dot" aria-hidden="true" />
      <span className="connecting-reassurance">{refreshReassurance}</span>
    </>}
    {showDiagnostics && <>
      <span className="connecting-footer-dot" aria-hidden="true" />
      <DiagnosticsEntry label={diagnosticsLabel} />
    </>}
  </>
}

export function InitialJoinCard({
  status,
  join,
  controller,
  onOpenDetails,
}: {
  readonly status: string
  readonly join: InitialJoinState | undefined
  readonly controller: ReceiverController
  readonly onOpenDetails: (element: HTMLButtonElement) => void
}) {
  const t = useCopy(receiverCopy).connection
  const online = useSyncExternalStore(subscribeOnline, readOnline, () => true)
  const [motionDelayMs] = useState(() => readConnectingMotionDelayMs())
  const [roundState, setRoundState] = useState<InitialJoinCardRoundState>(() =>
    reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, join),
  )
  const reconciledRound = reconcileInitialJoinCardRound(roundState, join)
  if (reconciledRound !== roundState) {
    setRoundState(reconciledRound)
  }

  const { paused, round, slowElapsed, retryEngaged } = reconciledRound
  useEffect(() => {
    if (paused || retryEngaged) return
    const timer = window.setTimeout(() => {
      setRoundState(current => (current.round === round ? { ...current, slowElapsed: true } : current))
    }, SLOW_JOIN_REVEAL_MS)
    return () => window.clearTimeout(timer)
  }, [paused, retryEngaged, round])

  const nextAttemptAt = join?.kind === 'waiting' ? join.nextAttemptAt : undefined
  const cooldownUntil = join?.kind === 'waiting' || join?.kind === 'paused' ? join.cooldownUntil : undefined
  const retrySeconds = useCountdownSeconds(nextAttemptAt)
  const cooldownSeconds = useCountdownSeconds(cooldownUntil)

  const model = presentInitialJoinCard({
    join,
    fallbackStatus: status,
    online,
    slowElapsed,
    retryEngaged,
    retrySeconds,
    cooldownSeconds,
    t,
  })

  const handleCancel = () => {
    resetConnectingMotion()
    controller.cancelJoin()
  }

  return <FocusedStatusCard
    variant="connecting"
    tone={model.tone}
    activeMotion={model.activeMotion}
    motionDelayMs={motionDelayMs}
    preventPullRefresh
    icon={model.icon}
    title={model.title}
    subtitle={model.subtitle}
    body={<>
      {model.statusPill !== null && <InitialJoinStatusPillView pill={model.statusPill} />}
      {model.offlineNotice !== null && (
        <p className="connecting-offline-notice" role="status">
          <ReceiverIcon name="wifi-off" />
          <span>{model.offlineNotice}</span>
        </p>
      )}
    </>}
    actionsLayout={model.showContinueWaiting ? 'triple' : 'pair'}
    actions={<>
      {model.reconnect !== null && (
        <button
          type="button"
          className={model.reconnect.emphasis === 'primary' ? 'primary-action' : 'connecting-secondary-action'}
          disabled={model.reconnect.disabled}
          onClick={() => controller.requestReconnect()}
        >
          {model.reconnect.showIcon && <ReceiverIcon name="refresh" />}
          <span>{model.reconnect.label}</span>
        </button>
      )}
      {model.showContinueWaiting && (
        <button type="button" className="connecting-secondary-action" onClick={() => controller.continueJoinWaiting()}>
          {t.continueWaiting}
        </button>
      )}
      <button
        type="button"
        className={model.showContinueWaiting ? 'quiet-action connecting-cancel-quiet' : 'connecting-secondary-action'}
        onClick={handleCancel}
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
