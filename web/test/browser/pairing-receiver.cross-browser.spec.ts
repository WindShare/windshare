import { EventEmitter, on } from 'node:events'
import { ed25519 } from '@noble/curves/ed25519.js'
import { expect, type Page, test, type WebSocketRoute } from '@playwright/test'

import { canonicalRelayDialEndpoint } from '../../src/network/contracts/relay-endpoint'
import { PairingCode } from '../../src/pairing/code'
import { pairingContext, RECEIVER_IDENTITY, SENDER_IDENTITY, type PairingContext } from '../../src/pairing/context'
import { respond } from '../../src/pairing/spake2/confirmation'
import { Transcript } from '../../src/pairing/spake2/transcript'
import { portable, seal, senderReceipt, senderRecoveryRequest, vector } from '../protocol/pairing-fixtures'
import { BROWSER_CONTRACT_HOST_PATH } from './contract-host'

test('a fresh pickup worker after cancellation authenticates an independent sender', ({ page }) =>
  pickup(page, 'intact'))

test('a lost WSP4 is recovered from the same sender without repeating the exchange', ({ page }) =>
  pickup(page, 'lost'))

async function pickup(page: Page, frame: 'intact' | 'lost') {
  const service = String(vector.service)
  const digits = String(vector.code)
  const ctx = await pairingContext(service, new PairingCode(digits).slot())
  const writes = new EventEmitter()
  const messages = on(writes, 'command')
  await page.routeWebSocket(ctx.endpoint.joinURL, socket => {
    socket.onMessage(message => writes.emit('command', socket, message))
  })
  async function next(kind: number) {
    const { value } = await messages.next()
    const [socket, message] = value as [WebSocketRoute, Buffer]
    expect(Buffer.isBuffer(message)).toBe(true)
    expect([...message.subarray(0, 2)]).toEqual([1, kind])
    return { socket, body: message.subarray(2) }
  }
  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const link = portable('mixed-routes')
  const [result] = await Promise.all([
    receive(page, service, digits),
    deliver(ctx, link.bytes, frame, next),
  ])
  expect(result.aborted).toBe(true)
  expect(result.shareId).toBe(link.shareId)
  expect(result.relays.map(canonicalRelayDialEndpoint)).toEqual(link.dialEndpoints)
  expect(result.aliases).toEqual(link.nodeAliases)
}

function receive(page: Page, service: string, digits: string) {
  return page.evaluate(async ({ service, digits }) => {
    const codePath = '/src/pairing/code.ts'
    const contextPath = '/src/pairing/context.ts'
    const receiverPath = '/src/pairing/receiver.ts'
    const clientPath = '/src/application/pickup/client.ts'
    const { PairingCode } = await import(codePath) as typeof import('../../src/pairing/code')
    const { pairingContext } = await import(contextPath) as typeof import('../../src/pairing/context')
    const { startReceiver } = await import(receiverPath) as typeof import('../../src/pairing/receiver')
    const { pickupIntent, receivePickup } = await import(clientPath) as typeof import('../../src/application/pickup/client')
    const code = new PairingCode(digits)
    const ctx = await pairingContext(service, code.slot())
    const controller = new AbortController()
    const cancelled = startReceiver(ctx, code, controller.signal)
    controller.abort()
    const aborted = await cancelled.then(() => false, error => error === controller.signal.reason)
    let capability!: import('../../src/crypto/suite02-link').Suite02CapabilityLink
    const intent = pickupIntent(new AbortController(), {
      canAcceptCapability: () => true,
      acceptCapability(value) {
        capability = value
        return true
      },
    }, () => {}, () => {})
    const result = await receivePickup(intent, 'https://example.org/Team/p', code, {
      fetch: async () => Response.json({ pairing: { '/Team': '/Team/v2/pairing' } }),
    })
    if (result.kind !== 'accepted') throw new Error(`Pickup failed: ${result.kind}`)
    return { aborted, shareId: capability.shareId, relays: capability.relays, aliases: capability.nodeAliases }
  }, { service, digits })
}

async function deliver(
  ctx: PairingContext, bytes: Uint8Array, frame: 'intact' | 'lost',
  next: (kind: number) => Promise<{ socket: WebSocketRoute, body: Buffer }>,
) {
  // Only the Playwright host sees this test sender and the known scalar.
  // The browser samples its own ephemeral scalar with production randomness.
  const w = BigInt('0x' + String(vector.wBigEndian))
  const y = 0x304n
  const { Point } = ed25519
  const m = Point.fromHex('d048032c6ea0b6d697ddc2e86bda85a33adac920f1bf18e1b0c6d166a5cecdaf')
  const n = Point.fromHex('d3bfb518f44f3430f29d0c92af503865a1ed3281dc69b35dd868ba85f886c4ab')
  const pB = Point.BASE.multiply(y).add(n.multiply(w)).toBytes()

  const attempt = Buffer.alloc(16, 1)
  const slot = Buffer.from(ctx.slot)
  const join = await next(0x81)
  expect(join.body.subarray(0, slot.length)).toEqual(slot)
  const pA = Uint8Array.from(join.body.subarray(slot.length))
  let socket = join.socket
  socket.send(Buffer.from([1, 0xc1, ...attempt, ...pB]))
  const { body: proof } = await next(0x83)
  const shared = Point.fromBytes(pA).subtract(m.multiply(w)).multiply(8n * y).toBytes()
  const encoder = new TextEncoder()
  const transcript = new Transcript(
    { identity: encoder.encode(RECEIVER_IDENTITY), publicPoint: pA },
    { identity: encoder.encode(SENDER_IDENTITY), publicPoint: pB },
    shared, Buffer.from(String(vector.wBigEndian), 'hex'),
  )
  const { cB, key } = await respond(transcript, ctx.confirmationAAD, Uint8Array.from(proof))
  const ke = key.takeBytes()
  const payload = seal(ke, cB, bytes)
  // Keep the ciphertext on the sender until the browser proves possession
  // of the recovery key using only the repeated confirmation.
  if (frame === 'lost') {
    await socket.close()
    const resumed = await next(0x82)
    expect(resumed.body).toEqual(Buffer.concat([slot, attempt]))
    socket = resumed.socket
    socket.send(Buffer.from([1, 0xc3, ...cB]))
    const { body } = await next(0x84)
    expect([...body]).toEqual([...senderRecoveryRequest(ke, cB, 1)])
  }
  socket.send(Buffer.from([1, 0xc2, ...payload]))
  const { body } = await next(0x85)
  expect(body).toEqual(senderReceipt(ke, cB, payload))
  await socket.close()
}
