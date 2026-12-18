import { canRetryConnection, type ReceiverReconnectActivity } from '../../receiver/connection-state'
import type { InitialJoinReason, InitialJoinState } from '../../receiver/initial-join'
import type { receiverCopy } from '../locales/receiver'
import type { ReceiverConnection, ReceiverFailure } from '../model'
import type { AppIconName } from '../controls/AppIcon'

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

export interface JoiningCountdownTargets {
  readonly nextAttemptAt: number | undefined
  readonly cooldownUntil: number | undefined
}

export function joiningCountdownTargets(connection: ReceiverConnection): JoiningCountdownTargets {
  if (connection.kind === 'idle') {
    const join = connection.join
    return {
      nextAttemptAt: join?.kind === 'waiting' ? join.nextAttemptAt : undefined,
      cooldownUntil: join?.kind === 'waiting' || join?.kind === 'paused' ? join.cooldownUntil : undefined,
    }
  }
  if (connection.kind === 'reconnecting' && connection.activity.kind === 'waiting') {
    return { nextAttemptAt: connection.activity.retryAt, cooldownUntil: undefined }
  }
  return { nextAttemptAt: undefined, cooldownUntil: undefined }
}

function reconcileIdleJoinRound(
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

/**
 * Reconciles per-round card presentation state across lifecycle transitions.
 * Once an initial join window reveals retry controls, `retryEngaged` latches until
 * the window pauses or connects so alternating probe/wait cycles keep slots stable without jitter.
 */
export function reconcileInitialJoinCardRound(
  current: InitialJoinCardRoundState,
  connection: ReceiverConnection,
): InitialJoinCardRoundState {
  if (connection.kind === 'idle') {
    return reconcileIdleJoinRound(current, connection.join)
  }
  if (connection.kind === 'connected' && (current.paused || current.retryEngaged)) {
    // Handshake succeeded after retries; clear retry latches and start a fresh calm
    // slow-connection window while the initial root directory loads.
    return Object.freeze({
      round: current.round + 1,
      paused: false,
      slowElapsed: false,
      retryEngaged: false,
    })
  }
  return current
}

export interface InitialJoinCardInput {
  readonly connection: ReceiverConnection
  readonly online: boolean
  readonly slowElapsed: boolean
  readonly retryEngaged: boolean
  readonly retrySeconds: number
  readonly cooldownSeconds: number
  readonly t: typeof receiverCopy.en.connection
}

export type InitialJoinStatusPill =
  | { readonly kind: 'countdown'; readonly label: string }
  | { readonly kind: 'probing'; readonly label: string }

export interface InitialJoinReconnectAction {
  readonly emphasis: 'primary' | 'secondary'
  readonly disabled: boolean
  readonly showIcon: boolean
  readonly label: string
}

export interface InitialJoinCardModel {
  readonly tone: 'connecting' | 'paused'
  readonly activeMotion: boolean
  readonly preventPullRefresh: boolean
  readonly icon: AppIconName
  readonly title: string
  readonly subtitle: string | null
  readonly statusPill: InitialJoinStatusPill | null
  readonly offlineNotice: string | null
  readonly reconnect: InitialJoinReconnectAction | null
  readonly showContinueWaiting: boolean
  readonly refreshReassurance: string | null
  readonly showDiagnostics: boolean
}

type JoinLifecyclePresentation = Omit<InitialJoinCardModel, 'offlineNotice'>
type JoinSubjectCopy = Readonly<{ title: string; subtitle: string | null }>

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
    showIcon: !coolingDown,
    label: coolingDown ? t.pleaseWait : t.retryNow,
  }
}

function probingReconnectAction(
  t: typeof receiverCopy.en.connection,
): InitialJoinReconnectAction {
  // Keep the retry button's action label and icon stable while disabled so
  // status lives in the probing pill rather than repeating the heading.
  return {
    emphasis: 'secondary',
    disabled: true,
    showIcon: true,
    label: t.retryNow,
  }
}

function activeJoinSubject(
  scenario: 'bandwidth' | 'continuous' | 'initial',
  t: typeof receiverCopy.en.connection,
): JoinSubjectCopy {
  if (scenario === 'bandwidth') return { title: t.waitingBandwidth, subtitle: t.bandwidthStatus }
  if (scenario === 'continuous') return { title: t.waitingSender, subtitle: t.senderStatus }
  return { title: t.connectingSender, subtitle: null }
}

function presentActiveConnecting(
  subject: JoinSubjectCopy,
  options: Readonly<{
    statusPill: InitialJoinStatusPill | null
    reconnect: InitialJoinReconnectAction | null
    refreshReassurance: string | null
    showDiagnostics: boolean
  }>,
): JoinLifecyclePresentation {
  return {
    tone: 'connecting',
    activeMotion: true,
    preventPullRefresh: true,
    icon: 'connection',
    title: subject.title,
    subtitle: subject.subtitle,
    statusPill: options.statusPill,
    reconnect: options.reconnect,
    showContinueWaiting: false,
    refreshReassurance: options.refreshReassurance,
    showDiagnostics: options.showDiagnostics,
  }
}

function presentCalmConnecting(
  slowElapsed: boolean,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  // Active handshakes before any visible retry wait never expose a manual retry
  // button; after the slow threshold we reassure the user without interrupting progress.
  return presentActiveConnecting(
    { title: t.connectingSender, subtitle: slowElapsed ? t.slowConnection : null },
    {
      statusPill: null,
      reconnect: null,
      refreshReassurance: slowElapsed ? t.noNeedToRefresh : null,
      showDiagnostics: false,
    },
  )
}

export function pausedJoinTitle(reason: InitialJoinReason, t: typeof receiverCopy.en.connection): string {
  switch (reason) {
    case 'server': return t.relayUnavailable
    case 'bandwidth': return t.waitingBandwidth
    case 'timeout': return t.connectionTimedOut
    case 'unreachable': return t.unavailable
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
    // Keep pull-to-refresh suppressed while paused so reloading does not discard
    // the in-memory share key needed by Reconnect and Continue waiting.
    preventPullRefresh: true,
    icon: 'alert',
    title: pausedJoinTitle(join.reason, t),
    subtitle: join.reason === 'server' || join.reason === 'bandwidth' ? null : t.connectionTimeoutHint,
    statusPill: coolingDown ? { kind: 'countdown', label: t.retryAvailableIn(cooldownSeconds) } : null,
    reconnect: {
      emphasis: 'primary',
      disabled: coolingDown,
      showIcon: !coolingDown,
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
  if (!isVisibleRetryWait(join) && !retryEngaged) {
    return presentCalmConnecting(slowElapsed, t)
  }
  let scenario: 'bandwidth' | 'continuous' | 'initial' = 'initial'
  if (join.reason === 'bandwidth') scenario = 'bandwidth'
  else if (join.mode === 'continuous') scenario = 'continuous'
  const subject = join.reason === 'server' ? { title: t.relayUnavailable, subtitle: null } : activeJoinSubject(scenario, t)
  return presentActiveConnecting(subject, {
    statusPill: { kind: 'countdown', label: formatRetryCountdown(retrySeconds, t) },
    reconnect: waitingReconnectAction(cooldownSeconds > 0, t),
    refreshReassurance: t.retryingNoNeedToRefresh,
    showDiagnostics: join.mode === 'continuous',
  })
}

function presentConnecting(
  join: Extract<InitialJoinState, { kind: 'connecting' }>,
  slowElapsed: boolean,
  retryEngaged: boolean,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  const keepRetrySlots = retryEngaged || join.mode === 'continuous'
  if (join.congestion === 'bandwidth') {
    return presentActiveConnecting(activeJoinSubject('bandwidth', t), {
      statusPill: keepRetrySlots ? { kind: 'probing', label: t.retryingNow } : null,
      reconnect: keepRetrySlots ? probingReconnectAction(t) : null,
      refreshReassurance: keepRetrySlots ? t.retryingNoNeedToRefresh : t.noNeedToRefresh,
      showDiagnostics: join.mode === 'continuous',
    })
  }
  if (!keepRetrySlots) {
    return presentCalmConnecting(slowElapsed, t)
  }
  // Keep the status pill and action slots mounted during in-flight probes so
  // the card never shifts layout or implies canceling the active handshake.
  const scenario = join.mode === 'continuous' ? 'continuous' : 'initial'
  return presentActiveConnecting(activeJoinSubject(scenario, t), {
    statusPill: { kind: 'probing', label: t.retryingNow },
    reconnect: probingReconnectAction(t),
    refreshReassurance: t.retryingNoNeedToRefresh,
    showDiagnostics: join.mode === 'continuous',
  })
}

function reconnectingWaitSubject(
  reason: Extract<ReceiverReconnectActivity, { kind: 'waiting' }>['reason'],
  t: typeof receiverCopy.en.connection,
): JoinSubjectCopy {
  switch (reason) {
    // Reuse neutral bandwidth copy rather than the download-specific recovery message.
    case 'bandwidth': return { title: t.waitingBandwidth, subtitle: t.bandwidthStatus }
    case 'backoff': return { title: t.reconnecting, subtitle: t.backoff }
    case 'capacity': return { title: t.reconnecting, subtitle: t.capacity }
    case 'server': return { title: t.reconnecting, subtitle: t.server }
  }
}

function presentReconnecting(
  activity: ReceiverReconnectActivity,
  retrySeconds: number,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  // Post-handshake reconnect loops never enter a paused state, so keep diagnostics
  // accessible alongside the same probing/countdown slots used during initial join.
  if (activity.kind === 'connecting') {
    return presentActiveConnecting(
      { title: t.reconnecting, subtitle: null },
      {
        statusPill: { kind: 'probing', label: t.retryingNow },
        reconnect: probingReconnectAction(t),
        refreshReassurance: t.retryingNoNeedToRefresh,
        showDiagnostics: true,
      },
    )
  }
  return presentActiveConnecting(reconnectingWaitSubject(activity.reason, t), {
    statusPill: { kind: 'countdown', label: formatRetryCountdown(retrySeconds, t) },
    reconnect: waitingReconnectAction(!canRetryConnection(activity), t),
    refreshReassurance: t.retryingNoNeedToRefresh,
    showDiagnostics: true,
  })
}

function presentTerminalConnection(
  connection: Extract<ReceiverConnection, { kind: 'ended' | 'unavailable' }>,
  t: typeof receiverCopy.en.connection,
): JoinLifecyclePresentation {
  let title = t.unavailable
  if (connection.kind === 'ended') title = t.shareEnded
  else if (connection.reason === 'access-denied') title = t.relayAccessDenied
  return {
    tone: 'paused',
    activeMotion: false,
    // Terminal connection states have no recoverable in-memory join left to protect.
    preventPullRefresh: false,
    icon: 'alert',
    title,
    subtitle: null,
    statusPill: null,
    reconnect: null,
    showContinueWaiting: false,
    refreshReassurance: null,
    showDiagnostics: true,
  }
}

function presentJoinLifecycle(input: InitialJoinCardInput): JoinLifecyclePresentation {
  const { connection, slowElapsed, retryEngaged, retrySeconds, cooldownSeconds, t } = input
  switch (connection.kind) {
    case 'idle': {
      const join = connection.join
      if (join === undefined) return presentCalmConnecting(slowElapsed, t)
      if (join.kind === 'paused') return presentPaused(join, cooldownSeconds, t)
      if (join.kind === 'waiting') {
        return presentWaiting(join, slowElapsed, retryEngaged, retrySeconds, cooldownSeconds, t)
      }
      return presentConnecting(join, slowElapsed, retryEngaged, t)
    }
    case 'connected':
      // Keep the calm connecting heading steady across the 0-RTT handshake -> root
      // commit transition instead of flashing an intermediate loading title.
      return presentCalmConnecting(slowElapsed, t)
    case 'reconnecting':
      return presentReconnecting(connection.activity, retrySeconds, t)
    case 'ended':
    case 'unavailable':
      return presentTerminalConnection(connection, t)
  }
}

export function showPartialStop(activity: InitialJoinState | ReceiverReconnectActivity | undefined): boolean {
  if (activity?.relayReport !== 'partial-stop') return false
  if (activity.kind === 'connecting') return !('congestion' in activity)
  return activity.reason === 'unreachable' || activity.reason === 'timeout' || activity.reason === 'backoff'
}

/**
 * Pure projection from connection timing and browser online hint to focused initial-join UI.
 * navigator.onLine is advisory only: it never masks paused/waiting states, disables recovery
 * controls, or promises automatic resumption past the finite initial join window.
 */
export function presentInitialJoinCard(input: InitialJoinCardInput): InitialJoinCardModel {
  const lifecycle = presentJoinLifecycle(input)
  const { connection } = input
  let partialStop = false
  if (connection.kind === 'idle') {
    // A fast alternative may still connect during the silent first backoffs.
    const { join } = connection
    const visible = input.retryEngaged || join?.kind === 'paused' || shouldEngageRetry(join)
    partialStop = visible && showPartialStop(join)
  }
  if (connection.kind === 'reconnecting') partialStop = showPartialStop(connection.activity)
  return {
    ...lifecycle,
    subtitle: partialStop ? input.t.partialStopHint : lifecycle.subtitle,
    offlineNotice: input.online ? null : input.t.offlineNotice,
  }
}

export interface InitialJoinFailureModel {
  readonly title: string
  readonly canTryAnotherLink: boolean
  readonly showBackHome: boolean
}

function initialJoinFailureCopy(
  failure: ReceiverFailure,
  t: typeof receiverCopy.en.connection,
): Readonly<{ readonly title: string; readonly canTryAnotherLink: boolean }> {
  if (typeof failure === 'string') {
    return { title: t.openFailureTitle, canTryAnotherLink: true }
  }
  switch (failure.kind) {
    case 'invalidLink':
      return { title: t.invalidLinkTitle, canTryAnotherLink: true }
    case 'shareEnded':
      return { title: t.shareEnded, canTryAnotherLink: true }
    case 'relayAccessDenied':
      return { title: t.relayAccessDenied, canTryAnotherLink: true }
    case 'secureContext':
      return { title: t.secureContextTitle, canTryAnotherLink: false }
    case 'browserCatalogLimit':
      return { title: t.browserCatalogLimitTitle, canTryAnotherLink: true }
    default:
      return { title: t.openFailureTitle, canTryAnotherLink: true }
  }
}

/**
 * Pure projection for terminal initial-join failures.
 * Missing WebCrypto (`secureContext`) is an environment-level failure of the
 * current document origin, so entering another link or key in this tab will
 * fail identically and must not be offered as a recovery CTA.
 * On the portal route (`/`), dismissing a recoverable failure already SPA-returns
 * home, so the separate full-navigation home link is kept only on share routes or
 * when no primary return CTA is offered.
 */
export function presentInitialJoinFailure(
  failure: ReceiverFailure,
  t: typeof receiverCopy.en.connection,
  isShareRoute = true,
): InitialJoinFailureModel {
  const { title, canTryAnotherLink } = initialJoinFailureCopy(failure, t)
  return {
    title,
    canTryAnotherLink,
    showBackHome: isShareRoute || !canTryAnotherLink,
  }
}
