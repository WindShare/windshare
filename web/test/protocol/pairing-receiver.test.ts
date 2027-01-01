import { beforeEach, describe, expect, it, vi } from 'vitest'

import { PairingCode } from '../../src/pairing/code'
import { pairingContext, type PairingContext } from '../../src/pairing/context'
import { startReceiver, type ReceiverReply, type ReceiverRequest } from '../../src/pairing/receiver'

class ControlledWorker {
  readonly requests: ReceiverRequest[] = []
  readonly terminate = vi.fn()
  onmessage!: (event: { data: ReceiverReply | null }) => void
  onerror!: (error: Error) => void
  onmessageerror!: () => void

  postMessage(request: ReceiverRequest, transfer: Transferable[]) {
    this.requests.push(structuredClone(request, { transfer }))
  }

  reply(kind: ReceiverReply['kind'], length = 32) {
    const bytes = new Uint8Array(length).fill(1)
    this.onmessage({ data: { kind, bytes } })
    return bytes
  }
}

const code = new PairingCode('042 000 000')
let context: PairingContext
let worker: ControlledWorker
let controller: AbortController
const frame = new Uint8Array(32)

beforeEach(async () => {
  context = await pairingContext('https://example.org', code.slot())
  controller = new AbortController()
  vi.stubGlobal('Worker', function () {
    worker = new ControlledWorker()
    return worker
  })
})

async function ready() {
  const start = startReceiver(context, code, controller.signal)
  worker.reply('pA')
  return (await start).receiver
}

async function readyForDelivery() {
  const receiver = await ready()
  const exchange = receiver.initiate(frame)
  worker.reply('cA')
  return (await exchange).delivery
}

describe('pickup worker ownership', () => {
  it('advances each handle once without letting a stale owner close its successor', async () => {
    const receiver = await ready()
    const peer = frame.slice()
    const exchanging = receiver.initiate(peer)
    peer.fill(1)
    await expect(receiver.initiate(frame)).rejects.toThrow(/consumed/u)
    expect(worker.requests[1]).toEqual({ kind: 'pB', bytes: frame })
    worker.reply('cA')
    const { delivery } = await exchanging
    receiver.destroy()
    const confirming = delivery.beginRecovery(frame)
    await expect(delivery.beginRecovery(frame)).rejects.toThrow(/consumed/u)
    expect(worker.requests.map(request => request.kind)).toEqual(['password', 'pB', 'cB'])
    expect(worker.terminate).not.toHaveBeenCalled()
    const ke = worker.reply('key', 16)
    const recovery = await confirming
    expect(ke).toEqual(new Uint8Array(16))
    await expect(delivery.beginRecovery(frame)).rejects.toThrow()
    await recovery.request()
    await recovery.request()
    expect(worker.requests.map(request => request.kind)).toEqual(['password', 'pB', 'cB'])
    controller.abort()
    await expect(recovery.request()).rejects.toBe(controller.signal.reason)
    await expect(recovery.open(frame)).rejects.toBe(controller.signal.reason)
    expect(worker.terminate).toHaveBeenCalledOnce()
  })

  it('rejects an aborted derivation and isolates the retry from old messages', async () => {
    const stale = startReceiver(context, code, controller.signal)
    const old = worker
    controller.abort()
    await expect(stale).rejects.toBe(controller.signal.reason)
    controller = new AbortController()
    const retry = startReceiver(context, code, controller.signal)
    old.reply('pA')
    expect(old.terminate).toHaveBeenCalledOnce()
    expect(worker.terminate).not.toHaveBeenCalled()
    worker.reply('pA')
    const { receiver } = await retry
    controller.abort()
    await expect(receiver.initiate(frame)).rejects.toBe(controller.signal.reason)
    expect(worker.terminate).toHaveBeenCalledOnce()
  })

  it.each(['queued', 'delivered'])('discards a %s key on cancellation before handoff', async timing => {
    const delivery = await readyForDelivery()
    const confirming = delivery.beginRecovery(frame)
    if (timing === 'queued') controller.abort()
    const stale = worker.reply('key', 16)
    if (timing === 'delivered') controller.abort()
    await expect(confirming).rejects.toBe(controller.signal.reason)
    expect(stale).toEqual(new Uint8Array(16))
    expect(worker.terminate).toHaveBeenCalledOnce()
  })

  it('cancels an in-flight exchange on explicit disposal', async () => {
    const receiver = await ready()
    const exchange = receiver.initiate(frame)
    receiver.destroy()
    worker.reply('cA')
    await expect(exchange).rejects.toThrow(/cancelled/u)
    await expect(receiver.initiate(frame)).rejects.toThrow()
    expect(worker.terminate).toHaveBeenCalledOnce()
  })

  it('closes on bad frame lengths before dispatch', async () => {
    const delivery = await readyForDelivery()
    await expect(delivery.beginRecovery(frame.subarray(1))).rejects.toThrow()
    await expect(delivery.beginRecovery(frame)).rejects.toThrow()
    expect(worker.requests).toHaveLength(2)
    expect(worker.terminate).toHaveBeenCalledOnce()
  })

  it.each([
    () => worker.reply('key', 16),
    () => worker.reply('cA', 31),
    () => worker.onmessage({ data: null }),
    () => worker.onerror(new Error(code.digits())),
    () => worker.onmessageerror(),
  ])('fails closed on invalid replies and worker errors (%#)', async fail => {
    const receiver = await ready()
    const exchange = receiver.initiate(frame)
    fail()
    await expect(exchange).rejects.toThrow(/^Pairing exchange failed$/u)
    await expect(receiver.initiate(frame)).rejects.toThrow()
    expect(worker.terminate).toHaveBeenCalledOnce()
  })
})
