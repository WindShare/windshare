import { describe, expect, it } from 'vitest'
import {
  INITIAL_JOIN_CARD_ROUND,
  presentInitialJoinCard,
  reconcileInitialJoinCardRound,
  VISIBLE_RETRY_WAIT_MILLISECONDS,
  type InitialJoinCardInput,
} from '../../src/ui/connection/initial-join-presentation'
import { receiverCopy } from '../../src/ui/locales/receiver'

const t = receiverCopy.en.connection

function baseInput(overrides: Partial<InitialJoinCardInput> = {}): InitialJoinCardInput {
  return {
    join: { kind: 'connecting', mode: 'initial' },
    fallbackStatus: '',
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
  it('keeps sub-second initial backoffs visually silent until the presentation threshold is met', () => {
    let round = INITIAL_JOIN_CARD_ROUND
    for (const delay of [100, 200, 400, 800, VISIBLE_RETRY_WAIT_MILLISECONDS - 1]) {
      const join = {
        kind: 'waiting' as const,
        mode: 'initial' as const,
        reason: 'unreachable' as const,
        nextAttemptAt: 1_000 + delay,
        delayMilliseconds: delay,
      }
      round = reconcileInitialJoinCardRound(round, join)
      expect(round.retryEngaged).toBe(false)
      const model = presentInitialJoinCard(baseInput({ join, retryEngaged: round.retryEngaged, retrySeconds: 1 }))
      expect(model.tone).toBe('connecting')
      expect(model.countdown).toBeNull()
      expect(model.reserveCountdownSlot).toBe(false)
      expect(model.reconnect).toBeNull()
    }
  })

  it('latches retry slots across alternating wait and probe cycles without shifting subtitle, action, or footer', () => {
    const initialWait = {
      kind: 'waiting' as const,
      mode: 'initial' as const,
      reason: 'unreachable' as const,
      nextAttemptAt: 3_250,
      delayMilliseconds: 1_600,
    }
    const engaged = reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, initialWait)
    expect(engaged.retryEngaged).toBe(true)

    const waitingModel = presentInitialJoinCard(baseInput({
      join: initialWait,
      slowElapsed: true,
      retryEngaged: engaged.retryEngaged,
      retrySeconds: 2,
    }))
    const probing = { kind: 'connecting' as const, mode: 'initial' as const }
    const stillEngaged = reconcileInitialJoinCardRound(engaged, probing)
    expect(stillEngaged).toBe(engaged)
    const probingModel = presentInitialJoinCard(baseInput({
      join: probing,
      slowElapsed: true,
      retryEngaged: stillEngaged.retryEngaged,
    }))

    expect(waitingModel.subtitle).toBeNull()
    expect(probingModel.subtitle).toBeNull()
    expect(waitingModel.reserveCountdownSlot).toBe(true)
    expect(probingModel.reserveCountdownSlot).toBe(true)
    expect(waitingModel.countdown).not.toBeNull()
    expect(probingModel.countdown).toBeNull()
    expect(waitingModel.reconnect).toEqual({ emphasis: 'secondary', disabled: false, label: t.retryNow })
    expect(probingModel.reconnect).toEqual({ emphasis: 'secondary', disabled: true, label: t.connecting })
    expect(waitingModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
    expect(probingModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
  })

  it('resets slowElapsed and retryEngaged across paused -> retry and engages immediately on paused -> continue', () => {
    const engaged = {
      ...reconcileInitialJoinCardRound(INITIAL_JOIN_CARD_ROUND, {
        kind: 'waiting',
        mode: 'initial',
        reason: 'unreachable',
        nextAttemptAt: 5_000,
        delayMilliseconds: 1_600,
      }),
      slowElapsed: true,
    }
    const paused = reconcileInitialJoinCardRound(engaged, { kind: 'paused', reason: 'unreachable' })
    expect(paused).toEqual({ round: 0, paused: true, slowElapsed: false, retryEngaged: false })

    const retried = reconcileInitialJoinCardRound(paused, { kind: 'connecting', mode: 'initial' })
    expect(retried).toEqual({ round: 1, paused: false, slowElapsed: false, retryEngaged: false })

    const continued = reconcileInitialJoinCardRound(paused, { kind: 'connecting', mode: 'continuous' })
    expect(continued).toEqual({ round: 1, paused: false, slowElapsed: false, retryEngaged: true })
  })

  it('unlocks manual retry once mandatory cooldown expires while the longer backoff countdown continues', () => {
    const join = {
      kind: 'waiting' as const,
      mode: 'continuous' as const,
      reason: 'unreachable' as const,
      nextAttemptAt: 35_000,
      delayMilliseconds: 30_000,
      cooldownUntil: 10_000,
    }
    const duringCooldown = presentInitialJoinCard(baseInput({
      join,
      retryEngaged: true,
      retrySeconds: 28,
      cooldownSeconds: 3,
    }))
    expect(duringCooldown.countdown).toBe(t.retryIn(28))
    expect(duringCooldown.reconnect).toEqual({ emphasis: 'secondary', disabled: true, label: t.pleaseWait })

    const afterCooldown = presentInitialJoinCard(baseInput({
      join,
      retryEngaged: true,
      retrySeconds: 24,
      cooldownSeconds: 0,
    }))
    expect(afterCooldown.countdown).toBe(t.retryIn(24))
    expect(afterCooldown.reconnect).toEqual({ emphasis: 'secondary', disabled: false, label: t.retryNow })
  })

  it('keeps in-flight bandwidth congestion honest without exposing an interrupting retry button on the first attempt', () => {
    const model = presentInitialJoinCard(baseInput({
      join: { kind: 'connecting', mode: 'initial', congestion: 'bandwidth' },
      retryEngaged: false,
    }))
    expect(model.tone).toBe('retrying')
    expect(model.title).toBe(t.waitingBandwidth)
    expect(model.subtitle).toBe(t.bandwidthStatus)
    expect(model.countdown).toBeNull()
    expect(model.reserveCountdownSlot).toBe(false)
    expect(model.reconnect).toBeNull()
    expect(model.refreshReassurance).toBe(t.noNeedToRefresh)

    const engagedModel = presentInitialJoinCard(baseInput({
      join: { kind: 'connecting', mode: 'initial', congestion: 'bandwidth' },
      retryEngaged: true,
    }))
    expect(engagedModel.refreshReassurance).toBe(t.retryingNoNeedToRefresh)
  })

  it('distinguishes slow initial connection reassurance from auto-retry reassurance', () => {
    const fast = presentInitialJoinCard(baseInput({
      join: { kind: 'connecting', mode: 'initial' },
      slowElapsed: false,
      retryEngaged: false,
    }))
    expect(fast.refreshReassurance).toBeNull()

    const slowFirstAttempt = presentInitialJoinCard(baseInput({
      join: { kind: 'connecting', mode: 'initial' },
      slowElapsed: true,
      retryEngaged: false,
    }))
    expect(slowFirstAttempt.subtitle).toBe(t.slowConnection)
    expect(slowFirstAttempt.refreshReassurance).toBe(t.noNeedToRefresh)
    expect(slowFirstAttempt.refreshReassurance).not.toBe(t.retryingNoNeedToRefresh)

    const slowHiddenBackoff = presentInitialJoinCard(baseInput({
      join: {
        kind: 'waiting',
        mode: 'initial',
        reason: 'unreachable',
        nextAttemptAt: 1_500,
        delayMilliseconds: VISIBLE_RETRY_WAIT_MILLISECONDS - 1,
      },
      slowElapsed: true,
      retryEngaged: false,
      retrySeconds: 1,
    }))
    expect(slowHiddenBackoff.refreshReassurance).toBe(t.noNeedToRefresh)

    const paused = presentInitialJoinCard(baseInput({
      join: { kind: 'paused', reason: 'unreachable' },
    }))
    expect(paused.refreshReassurance).toBeNull()
  })
})

describe('presentInitialJoinCard offline hint orthogonality', () => {
  const states: readonly { readonly name: string; readonly input: Partial<InitialJoinCardInput> }[] = [
    { name: 'initial connecting', input: { join: { kind: 'connecting', mode: 'initial' } } },
    { name: 'slow connecting', input: { join: { kind: 'connecting', mode: 'initial' }, slowElapsed: true } },
    {
      name: 'initial retry backoff',
      input: {
        join: { kind: 'waiting', mode: 'initial', reason: 'unreachable', nextAttemptAt: 5_000, delayMilliseconds: 4_000 },
        retryEngaged: true,
        retrySeconds: 4,
      },
    },
    {
      name: 'bandwidth wait',
      input: {
        join: {
          kind: 'waiting',
          mode: 'initial',
          reason: 'bandwidth',
          nextAttemptAt: 10_000,
          delayMilliseconds: 8_000,
          cooldownUntil: 10_000,
        },
        retryEngaged: true,
        retrySeconds: 8,
        cooldownSeconds: 8,
      },
    },
    {
      name: 'continuous sender waiting',
      input: {
        join: { kind: 'waiting', mode: 'continuous', reason: 'unreachable', nextAttemptAt: 20_000, delayMilliseconds: 15_000 },
        retryEngaged: true,
        retrySeconds: 15,
      },
    },
    {
      name: 'continuous sender in-flight probe',
      input: { join: { kind: 'connecting', mode: 'continuous' }, retryEngaged: true },
    },
    {
      name: 'paused unreachable',
      input: { join: { kind: 'paused', reason: 'unreachable' } },
    },
    {
      name: 'paused bandwidth with cooldown',
      input: { join: { kind: 'paused', reason: 'bandwidth', cooldownUntil: 12_000 }, cooldownSeconds: 12 },
    },
  ]

  it.each(states)('adds an advisory offline notice without altering lifecycle state or controls during $name', ({ input }) => {
    const onlineModel = presentInitialJoinCard(baseInput({ ...input, online: true }))
    const offlineModel = presentInitialJoinCard(baseInput({ ...input, online: false }))

    expect(onlineModel.offlineNotice).toBeNull()
    expect(offlineModel.offlineNotice).toBe(t.offlineNotice)
    expect({ ...offlineModel, offlineNotice: null }).toEqual(onlineModel)
  })

  it('keeps retry, continue waiting, and diagnostics actionable when paused while offline', () => {
    const paused = presentInitialJoinCard(baseInput({
      join: { kind: 'paused', reason: 'unreachable' },
      online: false,
    }))

    expect(paused.tone).toBe('paused')
    expect(paused.activeMotion).toBe(false)
    expect(paused.reconnect).toEqual({
      emphasis: 'primary',
      disabled: false,
      label: t.reconnect,
    })
    expect(paused.showContinueWaiting).toBe(true)
    expect(paused.showDiagnostics).toBe(true)
    expect(paused.offlineNotice).toBe(t.offlineNotice)
  })

  it('still honors mandatory server cooldown when paused while offline', () => {
    const cooled = presentInitialJoinCard(baseInput({
      join: { kind: 'paused', reason: 'bandwidth', cooldownUntil: 15_000 },
      cooldownSeconds: 10,
      online: false,
    }))

    expect(cooled.tone).toBe('paused')
    expect(cooled.reconnect).toEqual({
      emphasis: 'primary',
      disabled: true,
      label: t.pleaseWait,
    })
    expect(cooled.showContinueWaiting).toBe(true)
    expect(cooled.showDiagnostics).toBe(true)
    expect(cooled.countdown).not.toBeNull()
    expect(cooled.offlineNotice).toBe(t.offlineNotice)
  })
})
