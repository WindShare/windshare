import type { InitialJoinState } from '../../receiver/initial-join'
import type { receiverCopy } from '../locales/receiver'
import type { ReceiverIconName } from '../receiver-presentation/ReceiverIcon'

/** Sub-second initial backoffs resolve silently instead of flashing retry controls. */
export const VISIBLE_RETRY_WAIT_MILLISECONDS = 1_000

export interface InitialJoinCardRoundState {
  readonly round: number
  readonly paused: boolean
  readonly slowElapsed: boolean
  readonly retryEngaged: boolean
}

export const INITIAL_JOIN_CARD_ROUND: InitialJoinCardRoundState = Object.freeze({
  round: 0,
  paused: false,
  slowElapsed: false,
  retryEngaged: false,
})

export function isVisibleRetryWait(join: Extract<InitialJoinState, { kind: 'waiting' }>): boolean {
  return join.mode === 'continuous'
    || join.reason === 'bandwidth'
    || join.delayMilliseconds >= VISIBLE_RETRY_WAIT_MILLISECONDS
}

function shouldEngageRetry(join: InitialJoinState | undefined): boolean {
  if (join === undefined || join.kind === 'paused') return false
  if (join.kind === 'connecting') return join.mode === 'continuous'
  return isVisibleRetryWait(join)
}

/**
 * Reconciles per-round card presentation state across lifecycle transitions.
 * Once an initial join window reveals retry controls, `retryEngaged` latches until
 * the window pauses so alternating probe/wait cycles keep slots stable without jitter.
 */
export function reconcileInitialJoinCardRound(
  current: InitialJoinCardRoundState,
  join: InitialJoinState | undefined,
): InitialJoinCardRoundState {
  const paused = join?.kind === 'paused'
  if (paused !== current.paused) {
    return Object.freeze({
      round: paused ? current.round : current.round + 1,
      paused,
      slowElapsed: false,
      retryEngaged: !paused && shouldEngageRetry(join),
    })
  }
  if (!paused && !current.retryEngaged && shouldEngageRetry(join)) {
    return Object.freeze({ ...current, retryEngaged: true })
  }
  return current
}

export interface InitialJoinCardInput {
  readonly join: InitialJoinState | undefined
  readonly fallbackStatus: string
  readonly online: boolean
  readonly slowElapsed: boolean
  readonly retryEngaged: boolean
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
  readonly tone: 'connecting' | 'retrying' | 'paused'
  readonly activeMotion: boolean
  readonly icon: ReceiverIconName
  readonly title: string
  readonly subtitle: string | null
  readonly countdown: string | null
  readonly reserveCountdownSlot: boolean
  readonly offlineNotice: string | null
  readonly reconnect: InitialJoinReconnectAction | null
  readonly showContinueWaiting: boolean
  readonly refreshReassurance: string | null
  readonly showDiagnostics: boolean
}

type JoinLifecyclePresentation = Omit<InitialJoinCardModel, 'offlineNotice'>

function formatRetryCountdown(
  retrySeconds: number,
  t: typeof receiverCopy.en.connection,
): string {
  return retrySeconds > 0 ? t.retryIn(retrySeconds) : t.retryShortly
}

function waitingReconnectAction(
  coolingDown: boolean,
  t: typeof receiverCopy.en.connection,
): InitialJoinReconnectAction {
  return {
    emphasis: 'secondary',
    disabled: coolingDown,
    label: coolingDown ? t.pleaseWait : t.retryNow,
  }
}

function probingReconnectAction(
  t: typeof receiverCopy.en.connection,
): InitialJoinReconnectAction {
  return {
    emphasis: 'secondary',
    disabled: true,
    label: t.connecting,
  }
}

function presentCalmConnecting(
  title: string,
  slowElapsed: boolean,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  // Active handshakes before any visible retry wait never expose a manual retry
  // button; after the slow threshold we reassure the user without interrupting progress.
  return {
    tone: 'connecting',
    activeMotion: true,
    icon: 'connection',
    title,
    subtitle: slowElapsed ? t.slowConnection : null,
    countdown: null,
    reserveCountdownSlot: false,
    reconnect: null,
    showContinueWaiting: false,
    refreshReassurance: slowElapsed ? t.noNeedToRefresh : null,
    showDiagnostics: false,
  }
}

function presentPaused(
  join: Extract<InitialJoinState, { kind: 'paused' }>,
  cooldownSeconds: number,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  const coolingDown = cooldownSeconds > 0
  return {
    tone: 'paused',
    activeMotion: false,
    icon: 'alert',
    title: join.reason === 'bandwidth' ? t.relayUnavailable : t.senderUnreachable,
    subtitle: join.reason === 'bandwidth' ? t.bandwidthTimeout : t.unreachableStatus,
    countdown: coolingDown ? t.retryAvailableIn(cooldownSeconds) : null,
    reserveCountdownSlot: false,
    reconnect: {
      emphasis: 'primary',
      disabled: coolingDown,
      label: coolingDown ? t.pleaseWait : t.reconnect,
    },
    showContinueWaiting: true,
    refreshReassurance: null,
    showDiagnostics: true,
  }
}

function presentWaiting(
  join: Extract<InitialJoinState, { kind: 'waiting' }>,
  slowElapsed: boolean,
  retryEngaged: boolean,
  retrySeconds: number,
  cooldownSeconds: number,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  const coolingDown = cooldownSeconds > 0
  if (join.reason === 'bandwidth') {
    return {
      tone: 'retrying',
      activeMotion: true,
      icon: 'connection',
      title: t.waitingBandwidth,
      subtitle: t.bandwidthStatus,
      countdown: formatRetryCountdown(retrySeconds, t),
      reserveCountdownSlot: true,
      reconnect: waitingReconnectAction(coolingDown, t),
      showContinueWaiting: false,
      refreshReassurance: t.retryingNoNeedToRefresh,
      showDiagnostics: false,
    }
  }
  if (join.mode === 'continuous') {
    return {
      tone: 'retrying',
      activeMotion: true,
      icon: 'connection',
      title: t.waitingSender,
      subtitle: t.senderStatus,
      countdown: formatRetryCountdown(retrySeconds, t),
      reserveCountdownSlot: true,
      reconnect: waitingReconnectAction(coolingDown, t),
      showContinueWaiting: false,
      refreshReassurance: t.retryingNoNeedToRefresh,
      showDiagnostics: false,
    }
  }
  if (!isVisibleRetryWait(join) && !retryEngaged) {
    return presentCalmConnecting(t.connectingSender, slowElapsed, t)
  }
  return {
    tone: 'retrying',
    activeMotion: true,
    icon: 'connection',
    title: t.connectingSender,
    subtitle: null,
    countdown: formatRetryCountdown(retrySeconds, t),
    reserveCountdownSlot: true,
    reconnect: waitingReconnectAction(coolingDown, t),
    showContinueWaiting: false,
    refreshReassurance: t.retryingNoNeedToRefresh,
    showDiagnostics: false,
  }
}

function presentConnecting(
  join: Extract<InitialJoinState, { kind: 'connecting' }> | undefined,
  fallbackStatus: string,
  slowElapsed: boolean,
  retryEngaged: boolean,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  if (join === undefined) {
    return presentCalmConnecting(fallbackStatus || t.connectingSender, slowElapsed, t)
  }
  const keepRetrySlots = retryEngaged || join.mode === 'continuous'
  if (join.congestion === 'bandwidth') {
    return {
      tone: 'retrying',
      activeMotion: true,
      icon: 'connection',
      title: t.waitingBandwidth,
      subtitle: t.bandwidthStatus,
      countdown: null,
      reserveCountdownSlot: keepRetrySlots,
      reconnect: keepRetrySlots ? probingReconnectAction(t) : null,
      showContinueWaiting: false,
      refreshReassurance: keepRetrySlots ? t.retryingNoNeedToRefresh : t.noNeedToRefresh,
      showDiagnostics: false,
    }
  }
  if (join.mode === 'continuous') {
    // Keep the countdown and action slots mounted during in-flight probes so
    // the card never shifts layout or implies canceling the active handshake.
    return {
      tone: 'retrying',
      activeMotion: true,
      icon: 'connection',
      title: t.waitingSender,
      subtitle: t.senderStatus,
      countdown: null,
      reserveCountdownSlot: true,
      reconnect: probingReconnectAction(t),
      showContinueWaiting: false,
      refreshReassurance: t.retryingNoNeedToRefresh,
      showDiagnostics: false,
    }
  }
  if (retryEngaged) {
    // Preserve engaged retry slots across subsequent probes to prevent the
    // card from collapsing and expanding on every backoff cycle.
    return {
      tone: 'retrying',
      activeMotion: true,
      icon: 'connection',
      title: t.connectingSender,
      subtitle: null,
      countdown: null,
      reserveCountdownSlot: true,
      reconnect: probingReconnectAction(t),
      showContinueWaiting: false,
      refreshReassurance: t.retryingNoNeedToRefresh,
      showDiagnostics: false,
    }
  }
  return presentCalmConnecting(t.connectingSender, slowElapsed, t)
}

function presentJoinLifecycle(input: InitialJoinCardInput): JoinLifecyclePresentation {
  const { join, fallbackStatus, slowElapsed, retryEngaged, retrySeconds, cooldownSeconds, t } = input
  if (join?.kind === 'paused') return presentPaused(join, cooldownSeconds, t)
  if (join?.kind === 'waiting') {
    return presentWaiting(join, slowElapsed, retryEngaged, retrySeconds, cooldownSeconds, t)
  }
  return presentConnecting(join, fallbackStatus, slowElapsed, retryEngaged, t)
}

/**
 * Pure projection from connection timing and browser online hint to focused initial-join UI.
 * navigator.onLine is advisory only: it never masks paused/waiting states, disables recovery
 * controls, or promises automatic resumption past the finite initial join window.
 */
export function presentInitialJoinCard(input: InitialJoinCardInput): InitialJoinCardModel {
  return {
    ...presentJoinLifecycle(input),
    offlineNotice: input.online ? null : input.t.offlineNotice,
  }
}
