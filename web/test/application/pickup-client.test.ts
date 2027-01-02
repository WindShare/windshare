import { EventEmitter, on } from 'node:events'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { pickupIntent } from '../../src/application/browser-share/pickup-handoff'
import { receivePickup } from '../../src/application/pickup/client'
import { concatBytes } from '../../src/crypto/bytes'
import type { Suite02CapabilityLink } from '../../src/crypto/suite02-link'
import { PairingCode } from '../../src/pairing/code'
import { deliveryReceiver } from '../../src/pairing/delivery'
import type { OpenedDelivery } from '../../src/pairing/receipt'
import type { startReceiver } from '../../src/pairing/receiver'
import { SharedKey } from '../../src/pairing/spake2/shared-key'
import { MAX_JOIN_EVENT } from '../../src/pairing/wire'
import {
  expectedKe, expectedReceipt, expectedRequest, pointB, proofB, sealed, senderRecoveryRequest, vector,
} from '../protocol/pairing-fixtures'
import { FakeSocket } from '../transport/relay-receiver-fixture'
import { deferred } from './receive-coordinator-fixture'

const code = new PairingCode(String(vector.code))
const pageURL = 'https://example.org/Team/p'
const joinURL = 'wss://example.org/Team/v2/pairing/join'
const attempt = new Uint8Array(16).fill(9)
const slot = new TextEncoder().encode(code.slot())
const point = new Uint8Array(32).fill(1)
const proof = new Uint8Array(32).fill(2)
const answer = Uint8Array.of(1, 0xc1, ...attempt, ...pointB)
const delivered = Uint8Array.of(1, 0xc2, ...proofB, ...sealed)
const confirmation = Uint8Array.of(1, 0xc3, ...proofB)
const rejoin = Uint8Array.of(1, 0x82, ...slot, ...attempt)
const acknowledge = Uint8Array.of(1, 0x85, ...expectedReceipt)

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

function deferReceipt(opened: OpenedDelivery, wait: Promise<void>): OpenedDelivery {
  return { ...opened, receipt: async () => { await wait; return opened.receipt() } }
}

function pickup(options: { initiate?: Promise<void>, confirm?: Promise<void>, receipt?: Promise<void> } = {}) {
  const writes = new EventEmitter()
  const commands = on(writes, 'command')
  const peers: FakeSocket[] = []
  const factory = vi.fn(() => {
    const peer = new FakeSocket(false)
    const send = peer.send.bind(peer)
    peer.send = data => {
      send(data)
      writes.emit('command', peer.sent.at(-1), peer)
    }
    peers.push(peer)
    return peer
  })
  const recipient = {
    canAcceptCapability: vi.fn(() => true),
    acceptCapability: vi.fn<(capability: Suite02CapabilityLink) => boolean>(() => true),
  }
  const record = vi.fn()
  const intent = pickupIntent(new AbortController(), recipient, vi.fn(), record)
  const confirming = deferred<void>()
  const confirm = vi.fn(async (received: Uint8Array) => {
    confirming.resolve()
    await options.confirm
    expect(received).toEqual(proofB)
    return new SharedKey(expectedKe.slice())
  })
  const start = vi.fn<typeof startReceiver>(async (_context, _code, signal) => ({
    pA: point,
    receiver: {
      destroy: vi.fn(),
      async initiate(received) {
        expect(received).toEqual(pointB)
        await options.initiate
        const delivery = deliveryReceiver({ confirm, destroy: vi.fn() }, signal, crypto)
        const open = delivery.open
        delivery.open = async payload => {
          const opened = await open(payload)
          return options.receipt ? deferReceipt(opened, options.receipt) : opened
        }
        return { cA: proof.slice(), delivery }
      },
    },
  }))
  const result = receivePickup(intent, pageURL, code, {
    socketFactory: factory, start,
    fetch: async () => Response.json({ pairing: { '/Team': '/Team/v2/pairing' } }),
  })
  async function next(expected: Uint8Array): Promise<FakeSocket> {
    const { value } = await commands.next()
    const [command, peer] = value as [Uint8Array, FakeSocket]
    expect(command).toEqual(expected)
    return peer
  }
  const joined = () => next(Uint8Array.of(1, 0x81, ...slot, ...point))
  async function submitted() {
    const socket = await joined()
    socket.message(answer)
    expect(await next(Uint8Array.of(1, 0x83, ...proof))).toBe(socket)
    return socket
  }
  async function resumed() {
    await vi.advanceTimersByTimeAsync(0)
    await vi.advanceTimersToNextTimerAsync()
    return next(rejoin)
  }
  return { intent, recipient, peers, factory, start, confirm, confirming, record, result, joined, submitted, resumed, next }
}

describe('browser pickup exchange', () => {
  it('opens no socket on worker failure and hides its raw diagnostics', async () => {
    const flow = pickup()
    flow.start.mockRejectedValueOnce(new Error(code.digits()))
    expect(await flow.result).toEqual({ kind: 'unavailable' })
    expect(flow.factory).not.toHaveBeenCalled()
    expect(JSON.stringify(flow.record.mock.calls)).not.toContain(code.digits())
    expect(vi.getTimerCount()).toBe(0)
  })

  it('sends no authentication if the receiver became busy during derivation', async () => {
    const flow = pickup()
    flow.recipient.canAcceptCapability.mockReturnValueOnce(true).mockReturnValue(false)
    expect(await flow.result).toEqual({ kind: 'blocked' })
    expect(flow.start).toHaveBeenCalledOnce()
    expect(flow.peers.flatMap(peer => peer.sent)).toHaveLength(0)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('does not reconnect before proof or after a lost receipt', async () => {
    const early = pickup()
    const peer = await early.joined()
    peer.close()
    expect(await early.result).toEqual({ kind: 'failed', reason: 'network', proofSent: false })
    expect(early.factory).toHaveBeenCalledOnce()
    const late = pickup()
    const socket = await late.submitted()
    socket.message(delivered)
    socket.fail()
    expect(await late.result).toEqual({ kind: 'accepted' })
    await vi.runAllTimersAsync()
    expect(late.factory).toHaveBeenCalledOnce()
    expect(late.recipient.acceptCapability.mock.calls[0]![0].readSecret.some(Boolean)).toBe(true)
    expect(socket.sent).toHaveLength(2)
  })

  it('adopts before signing, acknowledges only matching duplicates and opens just once', async () => {
    const signing = deferred<void>()
    const flow = pickup({ receipt: signing.promise })
    const socket = await flow.submitted()
    socket.message(delivered)
    expect(await flow.result).toEqual({ kind: 'accepted' })
    expect(flow.factory).toHaveBeenCalledExactlyOnceWith(joinURL)
    expect(socket.sent).toHaveLength(2)
    const retained = flow.recipient.acceptCapability.mock.calls[0]![0]
    flow.intent.cancel()
    socket.message(delivered)
    signing.resolve()
    expect(await flow.next(acknowledge)).toBe(socket)
    expect(await flow.next(acknowledge)).toBe(socket)
    await vi.advanceTimersByTimeAsync(0)
    expect(flow.recipient.acceptCapability).toHaveBeenCalledOnce()
    expect(retained.readSecret.some(Boolean)).toBe(true)
    expect(socket.readyState).toBe(3)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('bounds a stalled receipt independently from the adopted share', async () => {
    const signing = deferred<void>()
    const flow = pickup({ receipt: signing.promise })
    const socket = await flow.submitted()
    socket.message(delivered)
    expect(await flow.result).toEqual({ kind: 'accepted' })
    await vi.runAllTimersAsync()
    signing.resolve()
    await vi.advanceTimersByTimeAsync(0)
    expect(flow.record).toHaveBeenCalledWith('pickup-receipt-failed')
    expect(socket.readyState).toBe(3)
    expect(socket.sent).toHaveLength(2)
    expect(flow.recipient.acceptCapability.mock.calls[0]![0].readSecret.some(Boolean)).toBe(true)
  })

  it('rejoins the same attempt through sender downtime, busy peer and lost recovery request', async () => {
    const flow = pickup()
    const first = await flow.submitted()
    first.close()
    const suspended = await flow.resumed()
    // The original sender can still be waiting out an upgrade cooldown.
    await vi.advanceTimersByTimeAsync(4_000)
    suspended.message(Uint8Array.of(1, 0xc4, 1))
    const busy = await flow.resumed()
    busy.message(Uint8Array.of(1, 0xc4, 2))
    const lost = await flow.resumed()
    lost.message(confirmation)
    expect(await flow.next(Uint8Array.of(1, 0x84, ...expectedRequest))).toBe(lost)
    lost.fail()
    const recovered = await flow.resumed()
    recovered.message(confirmation)
    const second = senderRecoveryRequest(expectedKe, proofB, 2)
    expect(await flow.next(Uint8Array.of(1, 0x84, ...second))).toBe(recovered)
    first.message(delivered)
    lost.message(delivered)
    recovered.message(delivered)
    expect(await flow.result).toEqual({ kind: 'accepted' })
    expect(await flow.next(acknowledge)).toBe(recovered)
    recovered.close()
    await vi.advanceTimersByTimeAsync(0)
    expect(flow.start).toHaveBeenCalledOnce()
    expect(flow.confirm).toHaveBeenCalledOnce()
    expect(flow.recipient.acceptCapability).toHaveBeenCalledOnce()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('stops on a changed recovery proof, without signing a second request', async () => {
    const flow = pickup()
    const first = await flow.submitted()
    first.close()
    const lost = await flow.resumed()
    lost.message(confirmation)
    await flow.next(Uint8Array.of(1, 0x84, ...expectedRequest))
    lost.close()
    const replacement = await flow.resumed()
    replacement.message(Uint8Array.of(1, 0xc3, ...proof))
    expect(await flow.result).toMatchObject({ kind: 'failed', reason: 'protocol', proofSent: true })
    expect(replacement.sent).toEqual([rejoin])
    expect(flow.confirm).toHaveBeenCalledOnce()
  })

  it('bounds silent recovery attempts by a single delivery deadline', async () => {
    const flow = pickup()
    await flow.submitted()
    await vi.advanceTimersByTimeAsync(30_000)
    expect(await flow.result).toEqual({ kind: 'failed', reason: 'timeout', proofSent: true })
    expect(flow.start).toHaveBeenCalledOnce()
    expect(flow.peers.length).toBeGreaterThan(1)
    for (const peer of flow.peers.slice(1)) expect(peer.sent).toEqual([rejoin])
    expect(flow.peers.every(peer => peer.readyState === 3)).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['cancel', 'busy', 'wake'] as const)('withholds proof after %s during worker exchange', async action => {
    const worker = deferred<void>()
    const flow = pickup({ initiate: worker.promise })
    const socket = await flow.joined()
    socket.message(answer)
    await vi.advanceTimersByTimeAsync(0)
    if (action === 'cancel') flow.intent.cancel()
    if (action === 'busy') flow.recipient.canAcceptCapability.mockReturnValue(false)
    if (action === 'wake') vi.setSystemTime(Date.now() + 60_000)
    worker.resolve()
    const result = await flow.result
    if (action === 'wake') expect(result).toEqual({ kind: 'failed', reason: 'timeout', proofSent: false })
    else expect(result).toEqual({ kind: action === 'busy' ? 'blocked' : 'cancelled' })
    expect(socket.sent).toHaveLength(1)
    expect(socket.readyState).toBe(3)
    expect(flow.start).toHaveBeenCalledOnce()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('does not accept or acknowledge a late decryption after cancellation', async () => {
    const worker = deferred<void>()
    const flow = pickup({ confirm: worker.promise })
    const socket = await flow.submitted()
    socket.message(delivered)
    await flow.confirming.promise
    flow.intent.cancel()
    expect(await flow.result).toEqual({ kind: 'cancelled' })
    worker.resolve()
    await vi.advanceTimersByTimeAsync(0)
    expect(socket.sent).toHaveLength(2)
    expect(flow.recipient.acceptCapability).not.toHaveBeenCalled()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('discards a rejected capability without a receipt', async () => {
    const flow = pickup()
    const socket = await flow.submitted()
    flow.recipient.acceptCapability.mockReturnValue(false)
    socket.message(delivered)
    expect(await flow.result).toEqual({ kind: 'rejected' })
    expect(flow.recipient.acceptCapability.mock.calls[0]![0].readSecret.some(Boolean)).toBe(false)
    expect(socket.sent).toHaveLength(2)
    expect(socket.readyState).toBe(3)
  })

  it('reports a synchronous proof write failure without recovery or socket diagnostics', async () => {
    const flow = pickup()
    const socket = await flow.joined()
    socket.sendFailure = new Error(code.digits())
    socket.message(answer)
    expect(await flow.result).toEqual({ kind: 'failed', reason: 'network', proofSent: false })
    expect(flow.peers).toHaveLength(1)
    expect(socket.sent).toHaveLength(1)
    expect(JSON.stringify(flow.record.mock.calls)).not.toContain(code.digits())
    expect(vi.getTimerCount()).toBe(0)
  })

  it('never retries authentication or recovery on a corrupted delivery', async () => {
    const flow = pickup()
    const socket = await flow.submitted()
    const corrupted = delivered.slice()
    corrupted[corrupted.length - 1] = corrupted.at(-1)! ^ 1
    socket.message(corrupted)
    expect(await flow.result).toEqual({ kind: 'failed', reason: 'protocol', proofSent: true })
    expect(flow.peers).toHaveLength(1)
    expect(flow.recipient.acceptCapability).not.toHaveBeenCalled()
    expect(socket.sent).toHaveLength(2)
  })

  it('aborts a pending recovery backoff and ignores stale delivery frames', async () => {
    const flow = pickup()
    const socket = await flow.submitted()
    socket.fail()
    await vi.advanceTimersByTimeAsync(0)
    flow.intent.cancel()
    socket.message(delivered)
    expect(await flow.result).toEqual({ kind: 'cancelled' })
    expect(flow.peers).toHaveLength(1)
    expect(flow.recipient.acceptCapability).not.toHaveBeenCalled()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('never replays a receipt for changed ciphertext', async () => {
    const flow = pickup()
    const socket = await flow.submitted()
    socket.message(delivered)
    socket.message(Uint8Array.of(1, 0xc2, ...proof, ...sealed))
    expect(await flow.result).toEqual({ kind: 'accepted' })
    await flow.next(acknowledge)
    await vi.advanceTimersByTimeAsync(0)
    expect(socket.sent).toHaveLength(3)
    expect(socket.readyState).toBe(3)
    expect(flow.recipient.acceptCapability).toHaveBeenCalledOnce()
  })

  it.each([
    [1, 'unavailable'], [2, 'busy'], [3, 'rateLimited'],
  ] as const)('returns refusal %i without another attempt', async (id, reason) => {
    const flow = pickup()
    const socket = await flow.submitted()
    socket.message(Uint8Array.of(1, 0xc4, id))
    expect(await flow.result).toEqual({ kind: 'failed', reason, proofSent: true })
    expect(flow.factory).toHaveBeenCalledOnce()
    expect(socket.readyState).toBe(3)
    expect(JSON.stringify(flow.record.mock.calls)).not.toContain(code.digits())
  })

  it.each([delivered, new Uint8Array(MAX_JOIN_EVENT + 1), concatBytes([answer, proof])])(
    'rejects out-of-order and malformed messages before proof', async message => {
      const flow = pickup()
      const socket = await flow.joined()
      socket.message(message)
      expect(await flow.result).toEqual({ kind: 'failed', reason: 'protocol', proofSent: false })
      expect(socket.sent).toHaveLength(1)
      expect(vi.getTimerCount()).toBe(0)
    },
  )
})
