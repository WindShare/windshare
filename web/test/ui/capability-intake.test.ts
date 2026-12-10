import { describe, expect, it, vi } from 'vitest'
import { SenderObjectError } from '../../src/crypto/sender-object'
import { InitialDescriptorAuthenticationError } from '../../src/receiver/recovery-failure'
import { RelayEndpointFailure } from '../../src/receiver/relay-selection/race'
import { BrowserCapabilityIntake } from '../../src/ui/capability/intake'
import { ReceiverController } from '../../src/ui/controller'
import { joinFailure, mapReceiverFailure } from '../../src/ui/controller/failures'
import { BrowserReceiverGateway } from '../../src/application/browser-share/gateway'

describe('capability presentation intake', () => {
  it('activates direct and pasted links before the first connection milestone', async () => {
    const start = vi.fn()
    const intake = new BrowserCapabilityIntake(start)
    const observed: number[] = []
    const controller = new ReceiverController(new BrowserReceiverGateway(), {
      capabilityIntake: intake,
      trace: { current: event => {
        if (event.name === 'join_transition' && event.transition === 'started') observed.push(start.mock.calls.length)
      } },
    })
    controller.initialize({ pageUrl: 'https://receiver.invalid/', capabilityInput: null, diagnosticsRequested: true })
    expect(start).toHaveBeenCalledTimes(1)
    controller.openLocation({
      pageUrl: 'https://receiver.invalid/',
      capabilityInput: 'https://receiver.invalid/share?trace=1#invalid',
    })
    await vi.waitFor(() => expect(observed).toEqual([2]))
    await controller.dispose()
  })

  it('leaves ordinary links, bare keys and malformed input to capability validation', () => {
    const start = vi.fn()
    const intake = new BrowserCapabilityIntake(start)
    for (const input of ['key', 'not a URL', 'https://receiver.invalid/share#trace=1', 'https://receiver.invalid/share?trace=0#key']) {
      intake.accept({ capabilityInput: input, pageUrl: 'https://receiver.invalid/' })
    }
    expect(start).not.toHaveBeenCalled()
  })

  it('does not let unavailable presentation consumers prevent joining', async () => {
    const controller = new ReceiverController(new BrowserReceiverGateway(), {
      capabilityIntake: { accept() { throw new Error('presentation unavailable') } },
    })
    controller.initialize({ pageUrl: 'https://receiver.invalid/', capabilityInput: null })
    controller.openLocation({
      pageUrl: 'https://receiver.invalid/',
      capabilityInput: 'invalid-key',
    })
    await vi.waitFor(() => expect(controller.getSnapshot().phase).toBe('failed'))
    await controller.dispose()
  })

  it('classifies unproven initial-join descriptor authentication failure as invalidLink without blaming post-join errors', () => {
    const auth = new SenderObjectError('authentication', 'descriptor ciphertext is invalid')
    const single = new RelayEndpointFailure('relay-a', auth)
    const allRelays = new AggregateError([single, new RelayEndpointFailure('relay-b', auth)])
    const initialSingle = new InitialDescriptorAuthenticationError(single)
    const initialAll = new InitialDescriptorAuthenticationError(allRelays)
    const mixed = new AggregateError([single, new Error('relay offline')])
    const malformed = new RelayEndpointFailure('relay-a', new SenderObjectError('malformed', 'truncated'))

    expect(joinFailure(initialSingle, 'detail')).toEqual({ kind: 'invalidLink', detail: 'detail' })
    expect(joinFailure(initialAll, 'detail')).toEqual({ kind: 'invalidLink', detail: 'detail' })
    // Raw descriptor AEAD failures without unproven initial-join promotion (e.g. after an earlier wave authenticated) stay open failures.
    expect(joinFailure(single, 'detail')).toEqual({ kind: 'open', detail: 'detail' })
    expect(joinFailure(mixed, 'detail')).toEqual({ kind: 'open', detail: 'detail' })
    expect(joinFailure(malformed, 'detail')).toEqual({ kind: 'open', detail: 'detail' })
    // Post-join redials already authenticated the capability; keep them out of invalidLink.
    expect(mapReceiverFailure(single, () => 'detail')).toBe('detail')
    expect(mapReceiverFailure(initialSingle, () => 'detail')).toBe('detail')
  })
})
