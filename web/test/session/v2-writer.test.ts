import { afterEach, describe, expect, it, vi } from 'vitest'
import { EnvelopeSealer } from '../../src/session/envelope'
import { decodeMessage, encodeBody, encodeMessage, MESSAGE_KIND } from '../../src/session/message'
import {
  SESSION_BACKGROUND_CONTROL_QUEUE,
  SESSION_REGULAR_CONTROL_QUEUE,
  SESSION_SEND_TIMEOUT_MILLISECONDS,
  SESSION_URGENT_CONTROL_QUEUE,
  SessionWriter,
} from '../../src/session/writer'
import { BackpressuredChannel, BINDING, deferred, KEY, openSent } from './v2-send-fixture'

afterEach(() => vi.useRealTimers())

const message = (seed: number) => encodeMessage(MESSAGE_KIND.listChildren, BigInt(seed), encodeBody([]))

describe('session writer delivery ownership', () => {
  it('withdraws queued work without consuming a sequence or closing the lane', async () => {
    const channel = new BackpressuredChannel()
    const failure = vi.fn()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: failure })
    const first = writer.send(message(1))
    await channel.sending.promise
    const signal = new AbortController()
    const withdrawn = writer.send(message(2), { signal: signal.signal })
    const reason = new Error('cancel queued')
    signal.abort(reason)
    await expect(withdrawn).rejects.toBe(reason)
    const last = writer.send(message(3))
    channel.unblock()
    await Promise.all([first, last])
    expect((await openSent(channel)).map(value => [value.sequence, value.message.operationId])).toEqual([
      [0n, 1n], [1n, 3n],
    ])
    expect(failure).not.toHaveBeenCalled()
    expect(channel.state).toBe('open')
  })

  it('withdraws queued followups while preserving the operation cancellation notification', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const reason = new Error('operation cancelled')
    const first = expect(writer.send(message(1))).rejects.toBe(reason)
    await channel.sending.promise
    const followup = expect(writer.send(message(1))).rejects.toBe(reason)
    const cancellation = writer.send(encodeMessage(MESSAGE_KIND.cancel, 1n, encodeBody([1])))
    const other = writer.send(message(2))
    writer.cancelPendingMessages(1n, reason)
    await Promise.all([first, followup])
    channel.unblock()
    await Promise.all([cancellation, other])
    expect((await openSent(channel)).map(value => value.message.kind)).toEqual([
      MESSAGE_KIND.listChildren, MESSAGE_KIND.cancel, MESSAGE_KIND.listChildren,
    ])
  })

  it('keeps the sealing turn after cancellation and sends its frame before later work', async () => {
    const channel = new BackpressuredChannel()
    channel.unblock()
    const seal = deferred<void>()
    const sealer = new EnvelopeSealer(KEY, BINDING)
    let calls = 0
    const writer = new SessionWriter(channel, {
      seal: async plaintext => { calls += 1; await seal.promise; return sealer.seal(plaintext) },
    }, { onFailure: () => undefined })
    const first = writer.enqueue(message(1))
    const next = writer.send(message(2))
    const reason = new Error('cancel during encryption')
    expect(first.cancel(reason)).toBe('committed')
    await expect(first.completion).rejects.toBe(reason)
    expect(calls).toBe(1)
    expect(channel.sent).toHaveLength(0)
    seal.resolve()
    await next
    expect((await openSent(channel)).map(value => value.sequence)).toEqual([0n, 1n])
  })

  it('retires a stalled delivery on its own deadline after its caller leaves', async () => {
    vi.useFakeTimers()
    const channel = new BackpressuredChannel()
    const failure = vi.fn(() => { channel.close().catch(() => undefined) })
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: failure })
    const active = writer.enqueue(message(1))
    await channel.sending.promise
    const reason = new Error('cancel while sending')
    active.cancel(reason)
    await expect(active.completion).rejects.toBe(reason)
    const queued = expect(writer.send(message(2))).rejects.toMatchObject({ scope: 'lane' })
    await vi.advanceTimersByTimeAsync(SESSION_SEND_TIMEOUT_MILLISECONDS)
    await queued
    expect(failure).toHaveBeenCalledOnce()
    expect(channel.state).toBe('closed')
    expect(channel.sent).toHaveLength(0)
    await expect(writer.send(message(3))).rejects.toThrow('send timed out')
  })

  it('rejects active work on close and never sends a late encryption result', async () => {
    vi.useFakeTimers()
    const channel = new BackpressuredChannel()
    channel.unblock()
    const sealed = deferred<Uint8Array<ArrayBuffer>>()
    const writer = new SessionWriter(channel, { seal: () => sealed.promise }, { onFailure: () => undefined })
    const active = writer.send(message(1))
    const reason = new Error('lane closed during encryption')
    writer.fail(reason)
    await expect(active).rejects.toBe(reason)
    expect(vi.getTimerCount()).toBe(0)
    sealed.resolve(new Uint8Array(1))
    await Promise.resolve()
    expect(channel.sent).toHaveLength(0)
  })

  it('retires on send failure instead of attempting a later sequence', async () => {
    const channel = new BackpressuredChannel()
    const failure = vi.fn()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: failure })
    const physicalFailure = { scope: 'lane', cause: expect.objectContaining({ message: 'Channel closed' }) }
    const first = expect(writer.send(message(1))).rejects.toMatchObject(physicalFailure)
    await channel.sending.promise
    const second = expect(writer.send(message(2))).rejects.toMatchObject(physicalFailure)
    await channel.close()
    await Promise.all([first, second])
    expect(failure).toHaveBeenCalledOnce()
    expect(channel.sent).toHaveLength(0)
  })

  it('orders urgent controls ahead of normal requests and trickle candidates last', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const head = writer.send(message(1))
    await channel.sending.promise

    const pending = [
      writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 10n, encodeBody([]))),
      writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 10n, encodeBody([]))),
      writer.send(encodeMessage(MESSAGE_KIND.listChildren, 20n, encodeBody([]))),
      writer.send(encodeMessage(MESSAGE_KIND.peerOffer, 21n, encodeBody([]))),
      writer.send(encodeMessage(MESSAGE_KIND.laneAttach, 22n, encodeBody([]))),
      writer.send(encodeMessage(MESSAGE_KIND.peerPathControl, undefined, encodeBody([]))),
    ]
    channel.unblock()
    await Promise.all([head, ...pending])
    expect((await openSent(channel)).map(value => value.message.kind)).toEqual([
      MESSAGE_KIND.listChildren,
      MESSAGE_KIND.laneAttach,
      MESSAGE_KIND.peerPathControl,
      MESSAGE_KIND.listChildren,
      MESSAGE_KIND.peerOffer,
      MESSAGE_KIND.peerCandidate,
      MESSAGE_KIND.peerCandidate,
    ])
  })

  it('bounds normal control bursts for waiting candidates without overtaking peer_offer', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const head = writer.send(message(1))
    await channel.sending.promise

    const pending: Promise<void>[] = []
    for (let i = 0; i < 8; i += 1) {
      pending.push(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, BigInt(100 + i), encodeBody([]))))
    }
    pending.push(writer.send(encodeMessage(MESSAGE_KIND.peerOffer, 50n, encodeBody([]))))
    pending.push(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 50n, encodeBody([]))))
    pending.push(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, 200n, encodeBody([]))))

    channel.unblock()
    await Promise.all([head, ...pending])
    const kinds = (await openSent(channel)).map(value => value.message.kind)
    expect(kinds.indexOf(MESSAGE_KIND.peerOffer)).toBeLessThan(kinds.indexOf(MESSAGE_KIND.peerCandidate))
    // After peer_offer drains, candidate yields ahead of the trailing requestBlocks burst.
    expect(kinds.indexOf(MESSAGE_KIND.peerCandidate)).toBeLessThan(kinds.lastIndexOf(MESSAGE_KIND.requestBlocks))
  })

  it('rejects sender-only terminal, data, and control frames without consuming a sequence', async () => {
    const channel = new BackpressuredChannel()
    const sendTerminalSpy = vi.spyOn(channel, 'sendTerminal')
    const failure = vi.fn()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: failure })

    const terminal = encodeMessage(
      MESSAGE_KIND.sessionTerminal,
      undefined,
      encodeBody(new Map<number, unknown>([[0, 1], [1, 0x1001], [2, 'stopped']])),
    )
    const fragmentHeader = new Uint8Array(12)
    fragmentHeader[0] = 1
    fragmentHeader[1] = MESSAGE_KIND.blockFragment
    fragmentHeader[11] = 1
    const dataFragment = decodeMessage(fragmentHeader)
    const peerAnswer = encodeMessage(MESSAGE_KIND.peerAnswer, 9n, encodeBody([]))

    expect(() => writer.enqueue(terminal)).toThrowError(expect.objectContaining({ scope: 'session' }))
    expect(() => writer.enqueue(dataFragment)).toThrowError(expect.objectContaining({ scope: 'session' }))
    expect(() => writer.enqueue(peerAnswer)).toThrowError(expect.objectContaining({ scope: 'session' }))

    channel.unblock()
    await writer.send(message(42))
    expect((await openSent(channel)).map(value => [value.sequence, value.message.operationId])).toEqual([
      [0n, 42n],
    ])
    expect(sendTerminalSpy).not.toHaveBeenCalled()
    expect(failure).not.toHaveBeenCalled()
  })

  it('reserves urgent capacity when normal controls fill the queue', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const head = writer.send(message(1))
    await channel.sending.promise

    const pending: Promise<void>[] = []
    for (let i = 0; i < SESSION_REGULAR_CONTROL_QUEUE; i += 1) {
      pending.push(writer.send(message(10 + i)))
    }
    expect(() => writer.enqueue(message(999))).toThrow('Session writer queue is full')
    expect(() => writer.enqueue(encodeMessage(MESSAGE_KIND.peerCandidate, 10n, encodeBody([]))))
      .toThrow('Session writer queue is full')

    for (let i = 0; i < SESSION_URGENT_CONTROL_QUEUE; i += 1) {
      pending.push(writer.send(encodeMessage(MESSAGE_KIND.laneAttach, BigInt(1_000 + i), encodeBody([]))))
    }
    expect(() => writer.enqueue(encodeMessage(MESSAGE_KIND.peerPathControl, undefined, encodeBody([]))))
      .toThrow('Session writer queue is full')

    channel.unblock()
    await Promise.all([head, ...pending])
    const kinds = (await openSent(channel)).map(value => value.message.kind)
    expect(kinds[1]).toBe(MESSAGE_KIND.laneAttach)
  })

  it('caps background candidates below the control limit so normal and urgent controls keep headroom', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const head = writer.send(message(1))
    await channel.sending.promise

    const pending: Promise<void>[] = []
    for (let i = 0; i < SESSION_BACKGROUND_CONTROL_QUEUE; i += 1) {
      pending.push(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 10n, encodeBody([]))))
    }
    expect(() => writer.enqueue(encodeMessage(MESSAGE_KIND.peerCandidate, 10n, encodeBody([]))))
      .toThrow('Session writer queue is full')

    const remainingNormal = SESSION_REGULAR_CONTROL_QUEUE - SESSION_BACKGROUND_CONTROL_QUEUE
    for (let i = 0; i < remainingNormal; i += 1) {
      pending.push(writer.send(message(100 + i)))
    }
    expect(() => writer.enqueue(message(999))).toThrow('Session writer queue is full')

    pending.push(writer.send(encodeMessage(MESSAGE_KIND.turnControl, undefined, encodeBody([]))))

    channel.unblock()
    await Promise.all([head, ...pending])
    const kinds = (await openSent(channel)).map(value => value.message.kind)
    expect(kinds[1]).toBe(MESSAGE_KIND.turnControl)
  })

  it('does not accumulate normal burst debt while no background candidates are waiting', async () => {
    const channel = new BackpressuredChannel()
    const pausedOnNinth = deferred<void>()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), {
      onFailure: () => undefined,
      observe: (msg, transition) => {
        if (transition === 'send_sealing' && msg.operationId === 109n) {
          channel.block()
          pausedOnNinth.resolve()
        }
      },
    })

    const pending: Promise<void>[] = []
    for (let i = 1; i <= 10; i += 1) {
      pending.push(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, BigInt(100 + i), encodeBody([]))))
    }
    await channel.sending.promise
    channel.unblock()
    await pausedOnNinth.promise
    await channel.sending.promise

    // Normal frames 101..109 drained continuously with Background empty while
    // frame 110 stayed queued; a freshly arriving candidate must not preempt 110.
    pending.push(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 50n, encodeBody([]))))
    channel.unblock()
    await Promise.all(pending)

    const sent = await openSent(channel)
    const tenthNormalIdx = sent.findIndex(v => v.message.operationId === 110n)
    const candidateIdx = sent.findIndex(v => v.message.kind === MESSAGE_KIND.peerCandidate)
    expect(tenthNormalIdx).toBeGreaterThan(-1)
    expect(candidateIdx).toBeGreaterThan(tenthNormalIdx)
  })

  it('clears normal burst debt when waiting background candidates are withdrawn', async () => {
    const channel = new BackpressuredChannel()
    const pausedOnNinth = deferred<void>()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), {
      onFailure: () => undefined,
      observe: (msg, transition) => {
        if (transition === 'send_sealing' && msg.operationId === 109n) {
          channel.block()
          pausedOnNinth.resolve()
        }
      },
    })

    const head = writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, 101n, encodeBody([])))
    await channel.sending.promise
    const pending: Promise<void>[] = [head]
    for (let i = 2; i <= 10; i += 1) {
      pending.push(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, BigInt(100 + i), encodeBody([]))))
    }
    const staleCandidate = writer.enqueue(encodeMessage(MESSAGE_KIND.peerCandidate, 50n, encodeBody([])))
    const reason = new Error('attempt cancelled')

    channel.unblock()
    await pausedOnNinth.promise
    await channel.sending.promise

    // Frames 102..109 drained 8 consecutive normal controls while staleCandidate waited.
    expect(staleCandidate.cancel(reason)).toBe('withdrawn')
    await expect(staleCandidate.completion).rejects.toBe(reason)

    pending.push(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 51n, encodeBody([]))))
    channel.unblock()
    await Promise.all(pending)

    const sent = await openSent(channel)
    const tenthNormalIdx = sent.findIndex(v => v.message.operationId === 110n)
    const freshCandidateIdx = sent.findIndex(v => v.message.operationId === 51n)
    expect(tenthNormalIdx).toBeGreaterThan(-1)
    expect(freshCandidateIdx).toBeGreaterThan(tenthNormalIdx)
  })

  it('withdraws queued messages across urgent, normal, and background tiers for a canceled operation', async () => {
    const channel = new BackpressuredChannel()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: () => undefined })
    const head = writer.send(message(1))
    await channel.sending.promise

    const reason = new Error('operation cancelled across tiers')
    const urgent = expect(writer.send(encodeMessage(MESSAGE_KIND.laneAttach, 7n, encodeBody([])))).rejects.toBe(reason)
    const normal = expect(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, 7n, encodeBody([])))).rejects.toBe(reason)
    const background = expect(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 7n, encodeBody([])))).rejects.toBe(reason)
    const cancellation = writer.send(encodeMessage(MESSAGE_KIND.cancel, 7n, encodeBody([1])))
    const unrelated = writer.send(message(8))

    writer.cancelPendingMessages(7n, reason)
    await Promise.all([urgent, normal, background])

    channel.unblock()
    await Promise.all([head, cancellation, unrelated])
    expect((await openSent(channel)).map(v => [v.message.kind, v.message.operationId])).toEqual([
      [MESSAGE_KIND.listChildren, 1n],
      [MESSAGE_KIND.cancel, 7n],
      [MESSAGE_KIND.listChildren, 8n],
    ])
  })

  it('fails queued messages across urgent, normal, and background tiers on send failure', async () => {
    const channel = new BackpressuredChannel()
    const failure = vi.fn()
    const writer = new SessionWriter(channel, new EnvelopeSealer(KEY, BINDING), { onFailure: failure })
    const physicalFailure = { scope: 'lane', cause: expect.objectContaining({ message: 'Channel closed' }) }

    const head = expect(writer.send(message(1))).rejects.toMatchObject(physicalFailure)
    await channel.sending.promise
    const urgent = expect(writer.send(encodeMessage(MESSAGE_KIND.laneAttach, 2n, encodeBody([])))).rejects.toMatchObject(physicalFailure)
    const normal = expect(writer.send(encodeMessage(MESSAGE_KIND.requestBlocks, 3n, encodeBody([])))).rejects.toMatchObject(physicalFailure)
    const background = expect(writer.send(encodeMessage(MESSAGE_KIND.peerCandidate, 4n, encodeBody([])))).rejects.toMatchObject(physicalFailure)

    await channel.close()
    await Promise.all([head, urgent, normal, background])
    expect(failure).toHaveBeenCalledOnce()
    expect(channel.sent).toHaveLength(0)
  })
})
