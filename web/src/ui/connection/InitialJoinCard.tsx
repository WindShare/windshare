import { useEffect, useState, useSyncExternalStore } from 'react'
import type { InitialJoinState } from '../../receiver/initial-join'
import type { ReceiverController } from '../controller'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { receiverCopy } from '../locales/receiver'
import { useCopy } from '../preferences/use-preferences'
import { ReceiverIcon } from '../receiver-presentation/ReceiverIcon'
import { useCountdownSeconds } from './countdown'
import {
  INITIAL_JOIN_CARD_ROUND,
  presentInitialJoinCard,
  reconcileInitialJoinCardRound,
  type InitialJoinCardRoundState,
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
  const [roundState, setRoundState] = useState<InitialJoinCardRoundState>(() =>
    reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, join),
  )
  const reconciledRound = reconcileInitialJoinCardRound(roundState, join)
  if (reconciledRound !== roundState) {
    setRoundState(reconciledRound)
  }

  const { paused, round, slowElapsed, retryEngaged } = reconciledRound
  useEffect(() => {
    if (paused) return
    const timer = window.setTimeout(() => {
      setRoundState(current => (current.round === round ? { ...current, slowElapsed: true } : current))
    }, SLOW_JOIN_REVEAL_MS)
    return () => window.clearTimeout(timer)
  }, [paused, round])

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

  return <section className="focused-stage" aria-label={model.title}>
    <div
      className="connecting-card"
      data-tone={model.tone}
      data-motion={model.activeMotion ? 'active' : 'calm'}
    >
      {model.activeMotion && <div className="connecting-beam" aria-hidden="true" />}
      <div className="connecting-emblem" aria-hidden="true">
        <ReceiverIcon name={model.icon} />
      </div>
      {/* Live status wraps heading and subtitle so <h1> keeps its native heading role while transitions announce as one unit. */}
      <div className="connecting-card-status" role="status">
        <h1 className="connecting-card-title">{model.title}</h1>
        {model.subtitle !== null && <p className="connecting-card-subtitle">{model.subtitle}</p>}
      </div>
      {(model.reserveCountdownSlot || model.countdown !== null) && (
        <div className="connecting-card-countdown-slot">
          {model.countdown !== null && (
            <p className="connecting-card-countdown" role="timer" aria-live="off">
              <ReceiverIcon name="clock" />
              <span>{model.countdown}</span>
            </p>
          )}
        </div>
      )}
      {model.offlineNotice !== null && (
        <p className="connecting-offline-notice" role="status">
          <ReceiverIcon name="wifi-off" />
          <span>{model.offlineNotice}</span>
        </p>
      )}
      <div className="connecting-card-actions" data-layout={model.showContinueWaiting ? 'triple' : 'pair'}>
        {model.reconnect !== null && (
          <button
            type="button"
            className={model.reconnect.emphasis === 'primary' ? 'primary-action' : 'connecting-secondary-action'}
            disabled={model.reconnect.disabled}
            onClick={() => controller.requestReconnect()}
          >
            {!model.reconnect.disabled && <ReceiverIcon name="refresh" />}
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
          onClick={() => controller.cancelJoin()}
        >
          {t.cancel}
        </button>
      </div>
      <div className="connecting-card-footer">
        <button
          className="connecting-encryption-pill"
          type="button"
          onClick={event => onOpenDetails(event.currentTarget)}
        >
          <ReceiverIcon name="lock" />
          <span>{t.encrypted}</span>
        </button>
        {model.showRefreshReassurance && <>
          <span className="connecting-footer-dot" aria-hidden="true" />
          <span className="connecting-reassurance">{t.noNeedToRefresh}</span>
        </>}
        {model.showDiagnostics && <>
          <span className="connecting-footer-dot" aria-hidden="true" />
          <DiagnosticsEntry label={t.exportDiagnostics} />
        </>}
      </div>
    </div>
  </section>
}
