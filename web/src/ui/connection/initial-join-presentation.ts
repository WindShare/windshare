import type { InitialJoinState } from '../../receiver/initial-join'
import type { receiverCopy } from '../locales/receiver'
import type { ReceiverIconName } from '../receiver-presentation/ReceiverIcon'

export interface InitialJoinCardInput {
  readonly join: InitialJoinState | undefined
  readonly fallbackStatus: string
  readonly online: boolean
  readonly slowElapsed: boolean
  readonly retrySeconds: number
  readonly cooldownSeconds: number
  readonly t: typeof receiverCopy.en.connection
}

export interface InitialJoinReconnectAction {
  readonly emphasis: 'primary' | 'secondary'
  readonly disabled: boolean
  readonly label: string
}

export interface InitialJoinCardModel {
  readonly tone: 'connecting' | 'retrying' | 'paused' | 'offline'
  readonly activeMotion: boolean
  readonly icon: ReceiverIconName
  readonly title: string
  readonly subtitle: string | null
  readonly countdown: string | null
  readonly reconnect: InitialJoinReconnectAction | null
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
    reconnect: {
      emphasis: 'primary',
      disabled: coolingDown,
      label: coolingDown ? t.pleaseWait : t.reconnect,
    },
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

function waitingReconnectAction(
  retryAt: number | undefined,
  coolingDown: boolean,
  t: typeof receiverCopy.en.connection,
): InitialJoinReconnectAction | null {
  if (retryAt === undefined) return null
  return {
    emphasis: 'secondary',
    disabled: coolingDown,
    label: coolingDown ? t.pleaseWait : t.retryNow,
  }
}

function presentBandwidthWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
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
    reconnect: waitingReconnectAction(join.retryAt, coolingDown, t),
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

function presentRetryingWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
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
    subtitle: null,
    countdown,
    reconnect: waitingReconnectAction(join.retryAt, coolingDown, t),
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

function presentWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
  retrySeconds: number,
  cooldownSeconds: number,
  t: typeof receiverCopy.en.connection,
): InitialJoinCardModel {
  const coolingDown = cooldownSeconds > 0
  if (join.reason === 'bandwidth') {
    return presentBandwidthWaiting(join, retrySeconds, coolingDown, t)
  }
  if (join.reason === 'retrying') {
    return presentRetryingWaiting(join, retrySeconds, coolingDown, t)
  }
  // In continuous sender-waiting mode, retryAt === undefined means a probe is
  // currently in flight; keep the slot disabled like ConnectionRecovery so it
  // neither shifts layout nor implies canceling the active handshake.
  const reconnect: InitialJoinReconnectAction = join.retryAt === undefined
    ? { emphasis: 'secondary', disabled: true, label: t.connecting }
    : { emphasis: 'secondary', disabled: coolingDown, label: coolingDown ? t.pleaseWait : t.retryNow }
  return {
    tone: 'retrying',
    activeMotion: true,
    icon: 'connection',
    title: t.waitingSender,
    subtitle: t.senderStatus,
    countdown: formatRetryCountdown(join.retryAt, retrySeconds, t),
    reconnect,
    showContinueWaiting: false,
    showRefreshReassurance: true,
    showDiagnostics: false,
  }
}

/** Pure projection from connection timing and online state to focused initial-join UI. */
export function presentInitialJoinCard(input: InitialJoinCardInput): InitialJoinCardModel {
  const { join, fallbackStatus, online, slowElapsed, retrySeconds, cooldownSeconds, t } = input
  if (!online) {
    return {
      tone: 'offline',
      activeMotion: false,
      icon: 'wifi-off',
      title: t.offlineTitle,
      subtitle: t.offlineStatus,
      countdown: null,
      reconnect: { emphasis: 'secondary', disabled: true, label: t.reconnect },
      showContinueWaiting: false,
      showRefreshReassurance: false,
      showDiagnostics: false,
    }
  }
  if (join?.kind === 'paused') return presentPaused(join, cooldownSeconds, t)
  if (join?.kind === 'waiting') {
    return presentWaiting(join, retrySeconds, cooldownSeconds, t)
  }
  // Active handshakes never expose a manual reconnect button; after the slow
  // threshold we reassure the user without tempting them to abort progress.
  return {
    tone: 'connecting',
    activeMotion: true,
    icon: 'connection',
    title: join === undefined ? (fallbackStatus || t.connectingSender) : t.connectingSender,
    subtitle: slowElapsed ? t.slowConnection : null,
    countdown: null,
    reconnect: null,
    showContinueWaiting: false,
    showRefreshReassurance: slowElapsed,
    showDiagnostics: false,
  }
}
