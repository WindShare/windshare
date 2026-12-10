import { describe, expect, it } from 'vitest'
import {
  presentInitialJoinCard,
  type InitialJoinCardInput,
} from '../../src/ui/connection/initial-join-presentation'
import { receiverCopy } from '../../src/ui/locales/receiver'

const t = receiverCopy.en.connection

function baseInput(overrides: Partial<InitialJoinCardInput> = {}): InitialJoinCardInput {
  return {
    join: { kind: 'connecting', attempt: 1 },
    fallbackStatus: '',
    online: true,
    slowElapsed: false,
    retrySeconds: 0,
    cooldownSeconds: 0,
    t,
    ...overrides,
  }
}

describe('presentInitialJoinCard offline hint orthogonality', () => {
  const states: readonly { readonly name: string; readonly input: Partial<InitialJoinCardInput> }[] = [
    { name: 'initial connecting', input: { join: { kind: 'connecting', attempt: 1 } } },
    { name: 'slow connecting', input: { join: { kind: 'connecting', attempt: 2 }, slowElapsed: true } },
    {
      name: 'retrying backoff',
      input: { join: { kind: 'waiting', reason: 'retrying', attempt: 3, retryAt: 5_000 }, retrySeconds: 4 },
    },
    {
      name: 'bandwidth wait',
      input: {
        join: { kind: 'waiting', reason: 'bandwidth', attempt: 2, retryAt: 10_000, cooldownUntil: 10_000 },
        retrySeconds: 8,
        cooldownSeconds: 8,
      },
    },
    {
      name: 'continuous sender waiting',
      input: { join: { kind: 'waiting', reason: 'sender', attempt: 1, retryAt: 20_000 }, retrySeconds: 15 },
    },
    {
      name: 'continuous sender in-flight probe',
      input: { join: { kind: 'waiting', reason: 'sender', attempt: 2 } },
    },
    {
      name: 'paused unreachable',
      input: { join: { kind: 'paused', reason: 'unreachable', attempt: 6 } },
    },
    {
      name: 'paused bandwidth with cooldown',
      input: { join: { kind: 'paused', reason: 'bandwidth', attempt: 2, retryAt: 12_000 }, cooldownSeconds: 12 },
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
      join: { kind: 'paused', reason: 'unreachable', attempt: 4 },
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
      join: { kind: 'paused', reason: 'bandwidth', attempt: 2, retryAt: 15_000 },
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
