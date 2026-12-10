import type { InitialJoinState } from '../../receiver/initial-join'
import type { receiverCopy } from '../locales/receiver'
import type { ReceiverIconName } from '../receiver-presentation/ReceiverIcon'

export interface InitialJoinCardInput {
  readonly join: InitialJoinState | undefined
  readonly fallbackStatus: string
  readonly online: boolean
  readonly slowElapsed: boolean
  readonly retryingFeedback: boolean
  readonly retrySeconds: number
  readonly cooldownSeconds: number
  readonly t: typeof receiverCopy.en.connection
}

export interface InitialJoinCardModel {
  readonly tone: 'connecting' | 'retrying' | 'paused' | 'offline'
  readonly activeMotion: boolean
  readonly icon: ReceiverIconName
  readonly title: string
  readonly subtitle: string | null
  readonly countdown: string | null
  readonly showReconnect: boolean
  readonly reconnectDisabled: boolean
  readonly reconnectLabel: string
  readonly showContinueWaiting: boolean
  readonly showRefreshReassurance: boolean
  readonly showDiagnostics: boolean
}

function presentPaused(
  join: Extract<InitialJoinState, { kind: 'paused' }>,
  cooldownSeconds: number,
  t: typeof receiverCopy.en.connection,
): InitialJoinCardModel {
  const coolingDown = cooldownSeconds > 0
  return {
    tone: 'paused',
    activeMotion: false,
    icon: 'alert',
    title: join.reason === 'bandwidth' ? t.relayUnavailable : t.senderUnreachable,
    subtitle: join.reason === 'bandwidth' ? t.bandwidthTimeout : t.unreachableStatus,
    countdown: coolingDown ? t.retryAvailableIn(cooldownSeconds) : null,
    showReconnect: true,
    reconnectDisabled: coolingDown,
    reconnectLabel: coolingDown ? t.pleaseWait : t.reconnect,
    showContinueWaiting: true,
    showRefreshReassurance: false,
    showDiagnostics: true,
  }
}

function formatRetryCountdown(
  retryAt: number | undefined,
  retrySeconds: number,
  t: typeof receiverCopy.en.connection,
): string | null {
  if (retryAt === undefined) return null
  return retrySeconds > 0 ? t.retryIn(retrySeconds) : t.retryShortly
}

function presentBandwidthWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
  retryingFeedback: boolean,
  retrySeconds: number,
  coolingDown: boolean,
  t: typeof receiverCopy.en.connection,
): InitialJoinCardModel {
  return {
    tone: 'retrying',
    activeMotion: true,
    icon: 'connection',
    title: t.waitingBandwidth,
    subtitle: t.bandwidthStatus,
    countdown: formatRetryCountdown(join.retryAt, retrySeconds, t),
    showReconnect: join.retryAt !== undefined,
    reconnectDisabled: coolingDown || retryingFeedback,
    reconnectLabel: coolingDown ? t.pleaseWait : t.reconnect,
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

function presentRetryingWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
  retryingFeedback: boolean,
  retrySeconds: number,
  coolingDown: boolean,
  t: typeof receiverCopy.en.connection,
): InitialJoinCardModel {
  const countdown = retrySeconds > 0
    ? t.retryAttemptIn(join.attempt, retrySeconds)
    : t.retryShortly
  return {
    tone: 'retrying',
    activeMotion: true,
    icon: 'connection',
    title: t.connectingSender,
    subtitle: retryingFeedback ? t.reconnectingNow : null,
    countdown,
    showReconnect: true,
    reconnectDisabled: coolingDown || retryingFeedback,
    reconnectLabel: coolingDown ? t.pleaseWait : t.reconnect,
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

function presentWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
  retryingFeedback: boolean,
  retrySeconds: number,
  cooldownSeconds: number,
  t: typeof receiverCopy.en.connection,
): InitialJoinCardModel {
  const coolingDown = cooldownSeconds > 0
  if (join.reason === 'bandwidth') {
    return presentBandwidthWaiting(join, retryingFeedback, retrySeconds, coolingDown, t)
  }
  if (join.reason === 'retrying') {
    return presentRetryingWaiting(join, retryingFeedback, retrySeconds, coolingDown, t)
  }
  return {
    tone: 'retrying',
    activeMotion: true,
    icon: 'connection',
    title: t.waitingSender,
    subtitle: retryingFeedback ? t.reconnectingNow : t.senderStatus,
    countdown: formatRetryCountdown(join.retryAt, retrySeconds, t),
    showReconnect: true,
    reconnectDisabled: coolingDown || retryingFeedback,
    reconnectLabel: coolingDown ? t.pleaseWait : t.reconnect,
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

function connectingSubtitle(
  attempt: number,
  slowElapsed: boolean,
  retryingFeedback: boolean,
  t: typeof receiverCopy.en.connection,
): string | null {
  if (retryingFeedback) return t.reconnectingNow
  if (attempt >= 2) return t.retryAttempt(attempt)
  if (slowElapsed) return t.slowConnection
  return null
}

/** Pure projection from connection timing and online state to focused initial-join UI. */
export function presentInitialJoinCard(input: InitialJoinCardInput): InitialJoinCardModel {
  const { join, fallbackStatus, online, slowElapsed, retryingFeedback, retrySeconds, cooldownSeconds, t } = input
  if (!online) {
    return {
      tone: 'offline',
      activeMotion: false,
      icon: 'wifi-off',
      title: t.offlineTitle,
      subtitle: t.offlineStatus,
      countdown: null,
      showReconnect: true,
      reconnectDisabled: true,
      reconnectLabel: t.reconnect,
      showContinueWaiting: false,
      showRefreshReassurance: false,
      showDiagnostics: false,
    }
  }
  if (join?.kind === 'paused') return presentPaused(join, cooldownSeconds, t)
  if (join?.kind === 'waiting') {
    return presentWaiting(join, retryingFeedback, retrySeconds, cooldownSeconds, t)
  }
  const attempt = join?.attempt ?? 1
  const slowOrRetrying = slowElapsed || attempt >= 2 || retryingFeedback
  return {
    tone: slowOrRetrying ? 'retrying' : 'connecting',
    activeMotion: true,
    icon: 'connection',
    title: join === undefined ? (fallbackStatus || t.connectingSender) : t.connectingSender,
    subtitle: connectingSubtitle(attempt, slowElapsed, retryingFeedback, t),
    countdown: null,
    showReconnect: slowOrRetrying,
    reconnectDisabled: retryingFeedback,
    reconnectLabel: t.reconnect,
    showContinueWaiting: false,
    showRefreshReassurance: slowOrRetrying,
    showDiagnostics: false,
  }
}
