import { describe, expect, it } from 'vitest'
import type { InitialJoinState } from '../../src/receiver/initial-join'
import {
  INITIAL_JOIN_CARD_ROUND,
  joiningCountdownTargets,
  presentInitialJoinCard,
  presentInitialJoinFailure,
  reconcileInitialJoinCardRound,
  VISIBLE_RETRY_WAIT_MILLISECONDS,
  type InitialJoinCardInput,
} from '../../src/ui/connection/initial-join-presentation'
import { receiverCopy } from '../../src/ui/locales/receiver'
import type { ReceiverConnection, ReceiverFailure } from '../../src/ui/model'

const t = receiverCopy.en.connection

function idleConnection(join?: InitialJoinState): ReceiverConnection {
  return join === undefined ? { kind: 'idle' } : { kind: 'idle', join }
}

function baseInput(overrides: Partial<InitialJoinCardInput> = {}): InitialJoinCardInput {
  return {
    connection: idleConnection({ kind: 'connecting', mode: 'initial' }),
    online: true,
    slowElapsed: false,
    retryEngaged: false,
    retrySeconds: 0,
    cooldownSeconds: 0,
    t,
    ...overrides,
  }
}

describe('presentInitialJoinCard presentation stability and state semantics', () => {
  it('keeps the initial connecting title steady before first join state and across handshake -> root browse', () => {
    const beforeState = presentInitialJoinCard(baseInput({ connection: idleConnection() }))
    const handshaking = presentInitialJoinCard(baseInput({ connection: idleConnection({ kind: 'connecting', mode: 'initial' }) }))
    const loadingRoot = presentInitialJoinCard(baseInput({ connection: { kind: 'connected' } }))

    expect(beforeState.title).toBe(t.connectingSender)
    expect(handshaking.title).toBe(t.connectingSender)
    expect(loadingRoot.title).toBe(t.connectingSender)
    expect(loadingRoot).toEqual(beforeState)

    // Slow-connection reassurance carries smoothly across calm handshake -> root browse
    // without flashing back to a blank card, while post-retry handshake completion clears retry latches.
    const slowCalm = { ...INITIAL_JOIN_CARD_ROUND, slowElapsed: true }
    expect(reconcileInitialJoinCardRound(slowCalm, { kind: 'connected' })).toBe(slowCalm)
    const slowLoadingRoot = presentInitialJoinCard(baseInput({
      connection: { kind: 'connected' },
      slowElapsed: true,
    }))
    expect(slowLoadingRoot.subtitle).toBe(t.slowConnection)
    expect(slowLoadingRoot.refreshReassurance).toBe(t.noNeedToRefresh)

    const engaged = reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, idleConnection({
      kind: 'waiting',
      mode: 'initial',
      reason: 'unreachable',
      nextAttemptAt: 5_000,
      delayMilliseconds: 1_600,
    }))
    expect(engaged.retryEngaged).toBe(true)
    const afterConnect = reconcileInitialJoinCardRound(engaged, { kind: 'connected' })
    expect(afterConnect).toEqual({
      round: engaged.round + 1,
      paused: false,
      slowElapsed: false,
      retryEngaged: false,
    })
  })

  it('keeps sub-second initial backoffs visually silent until the presentation threshold is met', () => {
    let round = INITIAL_JOIN_CARD_ROUND
    for (const delay of [100, 200, 400, 800, VISIBLE_RETRY_WAIT_MILLISECONDS - 1]) {
      const connection = idleConnection({
        kind: 'waiting',
        mode: 'initial',
        reason: 'unreachable',
        nextAttemptAt: 1_000 + delay,
        delayMilliseconds: delay,
      })
      round = reconcileInitialJoinCardRound(round, connection)
      expect(round.retryEngaged).toBe(false)
      const model = presentInitialJoinCard(baseInput({ connection, retryEngaged: round.retryEngaged, retrySeconds: 1 }))
      expect(model.tone).toBe('connecting')
      expect(model.statusPill).toBeNull()
      expect(model.reconnect).toBeNull()
      expect(model.showDiagnostics).toBe(false)
    }
  })

  it('latches retry slots across wait and probe cycles with a probing pill and stable disabled retry label', () => {
    const initialWait = idleConnection({
      kind: 'waiting',
      mode: 'initial',
      reason: 'unreachable',
      nextAttemptAt: 3_250,
      delayMilliseconds: 1_600,
    })
    const engaged = reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, initialWait)
    expect(engaged.retryEngaged).toBe(true)

    const waitingModel = presentInitialJoinCard(baseInput({
      connection: initialWait,
      slowElapsed: true,
      retryEngaged: engaged.retryEngaged,
      retrySeconds: 2,
    }))
    const probing = idleConnection({ kind: 'connecting', mode: 'initial' })
    const stillEngaged = reconcileInitialJoinCardRound(engaged, probing)
    expect(stillEngaged).toBe(engaged)
    const probingModel = presentInitialJoinCard(baseInput({
      connection: probing,
      slowElapsed: true,
      retryEngaged: stillEngaged.retryEngaged,
    }))

    expect(waitingModel.tone).toBe('connecting')
    expect(probingModel.tone).toBe('connecting')
    expect(waitingModel.subtitle).toBeNull()
    expect(probingModel.subtitle).toBeNull()
    expect(waitingModel.statusPill).toEqual({ kind: 'countdown', label: t.retryIn(2) })
    expect(probingModel.statusPill).toEqual({ kind: 'probing', label: t.retryingNow })
    expect(waitingModel.reconnect).toEqual({ emphasis: 'secondary', disabled: false, showIcon: true, label: t.retryNow })
    expect(probingModel.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: true, label: t.retryNow })
    expect(waitingModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
    expect(probingModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
    expect(waitingModel.showDiagnostics).toBe(false)
    expect(probingModel.showDiagnostics).toBe(false)
  })

  it('resets slowElapsed and retryEngaged across paused -> retry and engages immediately on paused -> continue', () => {
    const engaged = {
      ...reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, idleConnection({
        kind: 'waiting',
        mode: 'initial',
        reason: 'unreachable',
        nextAttemptAt: 5_000,
        delayMilliseconds: 1_600,
      })),
      slowElapsed: true,
    }
    const paused = reconcileInitialJoinCardRound(engaged, idleConnection({ kind: 'paused', reason: 'unreachable' }))
    expect(paused).toEqual({ round: 0, paused: true, slowElapsed: false, retryEngaged: false })

    const retried = reconcileInitialJoinCardRound(paused, idleConnection({ kind: 'connecting', mode: 'initial' }))
    expect(retried).toEqual({ round: 1, paused: false, slowElapsed: false, retryEngaged: false })

    const continued = reconcileInitialJoinCardRound(paused, idleConnection({ kind: 'connecting', mode: 'continuous' }))
    expect(continued).toEqual({ round: 1, paused: false, slowElapsed: false, retryEngaged: true })
  })

  it('unlocks manual retry once mandatory cooldown expires while the longer backoff countdown continues', () => {
    const connection = idleConnection({
      kind: 'waiting',
      mode: 'continuous',
      reason: 'unreachable',
      nextAttemptAt: 35_000,
      delayMilliseconds: 30_000,
      cooldownUntil: 10_000,
    })
    expect(joiningCountdownTargets(connection)).toEqual({
      nextAttemptAt: 35_000,
      cooldownUntil: 10_000,
    })

    const duringCooldown = presentInitialJoinCard(baseInput({
      connection,
      retryEngaged: true,
      retrySeconds: 28,
      cooldownSeconds: 3,
    }))
    expect(duringCooldown.statusPill).toEqual({ kind: 'countdown', label: t.retryIn(28) })
    expect(duringCooldown.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: false, label: t.pleaseWait })
    expect(duringCooldown.showDiagnostics).toBe(true)

    const afterCooldown = presentInitialJoinCard(baseInput({
      connection,
      retryEngaged: true,
      retrySeconds: 24,
      cooldownSeconds: 0,
    }))
    expect(afterCooldown.statusPill).toEqual({ kind: 'countdown', label: t.retryIn(24) })
    expect(afterCooldown.reconnect).toEqual({ emphasis: 'secondary', disabled: false, showIcon: true, label: t.retryNow })
    expect(afterCooldown.showDiagnostics).toBe(true)
  })

  it('keeps diagnostics accessible throughout continuous waiting and probing', () => {
    const continuousWaiting = presentInitialJoinCard(baseInput({
      connection: idleConnection({
        kind: 'waiting',
        mode: 'continuous',
        reason: 'unreachable',
        nextAttemptAt: 20_000,
        delayMilliseconds: 15_000,
      }),
      retryEngaged: true,
      retrySeconds: 15,
    }))
    const continuousProbing = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'continuous' }),
      retryEngaged: true,
    }))
    const continuousBandwidth = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'continuous', congestion: 'bandwidth' }),
      retryEngaged: true,
    }))

    expect(continuousWaiting.showDiagnostics).toBe(true)
    expect(continuousProbing.showDiagnostics).toBe(true)
    expect(continuousProbing.statusPill).toEqual({ kind: 'probing', label: t.retryingNow })
    expect(continuousBandwidth.showDiagnostics).toBe(true)
    expect(continuousBandwidth.statusPill).toEqual({ kind: 'probing', label: t.retryingNow })
  })

  it('keeps in-flight bandwidth congestion honest without exposing an interrupting retry button on the first attempt', () => {
    const model = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'initial', congestion: 'bandwidth' }),
      retryEngaged: false,
    }))
    expect(model.tone).toBe('connecting')
    expect(model.title).toBe(t.waitingBandwidth)
    expect(model.subtitle).toBe(t.bandwidthStatus)
    expect(model.statusPill).toBeNull()
    expect(model.reconnect).toBeNull()
    expect(model.refreshReassurance).toBe(t.noNeedToRefresh)
    expect(model.showDiagnostics).toBe(false)

    const engagedModel = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'initial', congestion: 'bandwidth' }),
      retryEngaged: true,
    }))
    expect(engagedModel.tone).toBe('connecting')
    expect(engagedModel.statusPill).toEqual({ kind: 'probing', label: t.retryingNow })
    expect(engagedModel.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: true, label: t.retryNow })
    expect(engagedModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
    expect(engagedModel.showDiagnostics).toBe(false)
  })

  it('keeps transitional join-absent snapshots aligned with calm initial connecting', () => {
    const initial = presentInitialJoinCard(baseInput({ connection: idleConnection({ kind: 'connecting', mode: 'initial' }) }))
    const pending = presentInitialJoinCard(baseInput({ connection: idleConnection() }))
    expect(pending).toEqual(initial)

    const slowInitial = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'initial' }),
      slowElapsed: true,
    }))
    const slowPending = presentInitialJoinCard(baseInput({ connection: idleConnection(), slowElapsed: true }))
    expect(slowPending).toEqual(slowInitial)
  })

  it('distinguishes slow initial connection reassurance from auto-retry reassurance', () => {
    const fast = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'initial' }),
      slowElapsed: false,
      retryEngaged: false,
    }))
    expect(fast.refreshReassurance).toBeNull()

    const slowFirstAttempt = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'connecting', mode: 'initial' }),
      slowElapsed: true,
      retryEngaged: false,
    }))
    expect(slowFirstAttempt.subtitle).toBe(t.slowConnection)
    expect(slowFirstAttempt.refreshReassurance).toBe(t.noNeedToRefresh)
    expect(slowFirstAttempt.refreshReassurance).not.toBe(t.retryingNoNeedToRefresh)

    const slowHiddenBackoff = presentInitialJoinCard(baseInput({
      connection: idleConnection({
        kind: 'waiting',
        mode: 'initial',
        reason: 'unreachable',
        nextAttemptAt: 1_500,
        delayMilliseconds: VISIBLE_RETRY_WAIT_MILLISECONDS - 1,
      }),
      slowElapsed: true,
      retryEngaged: false,
      retrySeconds: 1,
    }))
    expect(slowHiddenBackoff.refreshReassurance).toBe(t.noNeedToRefresh)

    const paused = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'paused', reason: 'unreachable' }),
    }))
    expect(paused.refreshReassurance).toBeNull()
  })

  it('projects post-handshake reconnect probing, countdowns, and manual retry admission during root browse', () => {
    const probing = presentInitialJoinCard(baseInput({
      connection: { kind: 'reconnecting', activity: { kind: 'connecting' } },
    }))
    expect(probing).toEqual({
      tone: 'connecting',
      activeMotion: true,
      preventPullRefresh: true,
      icon: 'connection',
      title: t.reconnecting,
      subtitle: null,
      statusPill: { kind: 'probing', label: t.retryingNow },
      offlineNotice: null,
      reconnect: { emphasis: 'secondary', disabled: true, showIcon: true, label: t.retryNow },
      showContinueWaiting: false,
      refreshReassurance: t.retryingNoNeedToRefresh,
      showDiagnostics: true,
    })

    const backoffConnection: ReceiverConnection = {
      kind: 'reconnecting',
      activity: { kind: 'waiting', reason: 'backoff', retryAt: 12_000 },
    }
    expect(joiningCountdownTargets(backoffConnection)).toEqual({
      nextAttemptAt: 12_000,
      cooldownUntil: undefined,
    })
    const backoff = presentInitialJoinCard(baseInput({
      connection: backoffConnection,
      retrySeconds: 4,
    }))
    expect(backoff.title).toBe(t.reconnecting)
    expect(backoff.subtitle).toBe(t.backoff)
    expect(backoff.statusPill).toEqual({ kind: 'countdown', label: t.retryIn(4) })
    expect(backoff.reconnect).toEqual({ emphasis: 'secondary', disabled: false, showIcon: true, label: t.retryNow })
    expect(backoff.showDiagnostics).toBe(true)

    const bandwidth = presentInitialJoinCard(baseInput({
      connection: { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'bandwidth', retryAt: 18_000 } },
      retrySeconds: 8,
    }))
    expect(bandwidth.title).toBe(t.waitingBandwidth)
    expect(bandwidth.subtitle).toBe(t.bandwidthStatus)
    expect(bandwidth.statusPill).toEqual({ kind: 'countdown', label: t.retryIn(8) })
    expect(bandwidth.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: false, label: t.pleaseWait })

    const server = presentInitialJoinCard(baseInput({
      connection: { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'server', retryAt: 22_000 } },
      retrySeconds: 10,
    }))
    expect(server.title).toBe(t.reconnecting)
    expect(server.subtitle).toBe(t.server)
    expect(server.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: false, label: t.pleaseWait })

    const capacity = presentInitialJoinCard(baseInput({
      connection: { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'capacity', retryAt: 25_000 } },
      retrySeconds: 12,
    }))
    expect(capacity.title).toBe(t.reconnecting)
    expect(capacity.subtitle).toBe(t.capacity)
    expect(capacity.reconnect).toEqual({ emphasis: 'secondary', disabled: true, showIcon: false, label: t.pleaseWait })
  })

  it('halts connecting motion and releases pull-to-refresh on terminal ended or unavailable connections', () => {
    const ended = presentInitialJoinCard(baseInput({
      connection: { kind: 'ended', reason: 'sender-stopped' },
    }))
    expect(ended.tone).toBe('paused')
    expect(ended.activeMotion).toBe(false)
    expect(ended.preventPullRefresh).toBe(false)
    expect(ended.icon).toBe('alert')
    expect(ended.title).toBe(t.shareEnded)
    expect(ended.reconnect).toBeNull()
    expect(ended.showDiagnostics).toBe(true)

    const accessDenied = presentInitialJoinCard(baseInput({
      connection: { kind: 'unavailable', reason: 'access-denied' },
    }))
    expect(accessDenied.activeMotion).toBe(false)
    expect(accessDenied.preventPullRefresh).toBe(false)
    expect(accessDenied.title).toBe(t.relayAccessDenied)

    const protocolFailed = presentInitialJoinCard(baseInput({
      connection: { kind: 'unavailable', reason: 'protocol-failed' },
    }))
    expect(protocolFailed.activeMotion).toBe(false)
    expect(protocolFailed.preventPullRefresh).toBe(false)
    expect(protocolFailed.title).toBe(t.unavailable)
  })
})

describe('presentInitialJoinCard offline hint orthogonality', () => {
  const states: readonly { readonly name: string; readonly input: Partial<InitialJoinCardInput> }[] = [
    { name: 'initial connecting', input: { connection: idleConnection({ kind: 'connecting', mode: 'initial' }) } },
    { name: 'slow connecting', input: { connection: idleConnection({ kind: 'connecting', mode: 'initial' }), slowElapsed: true } },
    { name: 'post-handshake root browse', input: { connection: { kind: 'connected' } } },
    {
      name: 'post-handshake reconnecting probe',
      input: { connection: { kind: 'reconnecting', activity: { kind: 'connecting' } } },
    },
    {
      name: 'post-handshake reconnecting wait',
      input: {
        connection: { kind: 'reconnecting', activity: { kind: 'waiting', reason: 'backoff', retryAt: 8_000 } },
        retrySeconds: 5,
      },
    },
    {
      name: 'initial retry backoff',
      input: {
        connection: idleConnection({ kind: 'waiting', mode: 'initial', reason: 'unreachable', nextAttemptAt: 5_000, delayMilliseconds: 4_000 }),
        retryEngaged: true,
        retrySeconds: 4,
      },
    },
    {
      name: 'bandwidth wait',
      input: {
        connection: idleConnection({
          kind: 'waiting',
          mode: 'initial',
          reason: 'bandwidth',
          nextAttemptAt: 10_000,
          delayMilliseconds: 8_000,
          cooldownUntil: 10_000,
        }),
        retryEngaged: true,
        retrySeconds: 8,
        cooldownSeconds: 8,
      },
    },
    {
      name: 'continuous sender waiting',
      input: {
        connection: idleConnection({ kind: 'waiting', mode: 'continuous', reason: 'unreachable', nextAttemptAt: 20_000, delayMilliseconds: 15_000 }),
        retryEngaged: true,
        retrySeconds: 15,
      },
    },
    {
      name: 'continuous sender in-flight probe',
      input: { connection: idleConnection({ kind: 'connecting', mode: 'continuous' }), retryEngaged: true },
    },
    {
      name: 'paused unreachable',
      input: { connection: idleConnection({ kind: 'paused', reason: 'unreachable' }) },
    },
    {
      name: 'paused bandwidth with cooldown',
      input: { connection: idleConnection({ kind: 'paused', reason: 'bandwidth', cooldownUntil: 12_000 }), cooldownSeconds: 12 },
    },
  ]

  it.each(states)('adds an advisory offline notice without altering lifecycle state or controls during $name', ({ input }) => {
    const onlineModel = presentInitialJoinCard(baseInput({ ...input, online: true }))
    const offlineModel = presentInitialJoinCard(baseInput({ ...input, online: false }))

    expect(onlineModel.offlineNotice).toBeNull()
    expect(offlineModel).toEqual({
      ...onlineModel,
      offlineNotice: t.offlineNotice,
      subtitle: onlineModel.subtitle === t.unreachableHint ? null : onlineModel.subtitle,
    })
  })

  it('keeps retry, continue waiting, and diagnostics actionable when paused while offline', () => {
    const paused = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'paused', reason: 'unreachable' }),
      online: false,
    }))

    expect(paused.tone).toBe('paused')
    expect(paused.activeMotion).toBe(false)
    expect(paused.preventPullRefresh).toBe(true)
    expect(paused.reconnect).toEqual({
      emphasis: 'primary',
      disabled: false,
      showIcon: true,
      label: t.reconnect,
    })
    expect(paused.showContinueWaiting).toBe(true)
    expect(paused.showDiagnostics).toBe(true)
    expect(paused.offlineNotice).toBe(t.offlineNotice)
  })

  it('still honors mandatory server cooldown when paused while offline', () => {
    const cooled = presentInitialJoinCard(baseInput({
      connection: idleConnection({ kind: 'paused', reason: 'bandwidth', cooldownUntil: 15_000 }),
      cooldownSeconds: 10,
      online: false,
    }))

    expect(cooled.tone).toBe('paused')
    expect(cooled.reconnect).toEqual({
      emphasis: 'primary',
      disabled: true,
      showIcon: false,
      label: t.pleaseWait,
    })
    expect(cooled.showContinueWaiting).toBe(true)
    expect(cooled.showDiagnostics).toBe(true)
    expect(cooled.statusPill).toEqual({ kind: 'countdown', label: t.retryAvailableIn(10) })
    expect(cooled.offlineNotice).toBe(t.offlineNotice)
  })
})

describe('presentInitialJoinFailure recovery action eligibility', () => {
  it('suppresses entering another link for environment-level secureContext failures while keeping back-home navigation', () => {
    const shareRouteModel = presentInitialJoinFailure(
      { kind: 'secureContext', detail: 'WebCrypto is not available in this runtime' },
      t,
      true,
    )
    const portalRouteModel = presentInitialJoinFailure(
      { kind: 'secureContext', detail: 'WebCrypto is not available in this runtime' },
      t,
      false,
    )

    expect(shareRouteModel).toEqual({
      title: t.secureContextTitle,
      canTryAnotherLink: false,
      showBackHome: true,
    })
    expect(portalRouteModel).toEqual({
      title: t.secureContextTitle,
      canTryAnotherLink: false,
      showBackHome: true,
    })
  })

  it('keeps entering another link available for share-scoped initial join failures and hides duplicate back-home on portal', () => {
    const shareScoped: readonly { readonly failure: ReceiverFailure; readonly title: string }[] = [
      { failure: { kind: 'invalidLink', detail: 'bad key' }, title: t.invalidLinkTitle },
      { failure: { kind: 'relayAccessDenied', detail: 'denied' }, title: t.relayAccessDenied },
      { failure: { kind: 'browserCatalogLimit', detail: 'too many entries' }, title: t.browserCatalogLimitTitle },
      { failure: { kind: 'open', detail: 'unexpected error' }, title: t.openFailureTitle },
      { failure: 'raw failure', title: t.openFailureTitle },
    ]

    for (const { failure, title } of shareScoped) {
      expect(presentInitialJoinFailure(failure, t, true)).toEqual({
        title,
        canTryAnotherLink: true,
        showBackHome: true,
      })
      expect(presentInitialJoinFailure(failure, t, false)).toEqual({
        title,
        canTryAnotherLink: true,
        showBackHome: false,
      })
    }
  })
})
