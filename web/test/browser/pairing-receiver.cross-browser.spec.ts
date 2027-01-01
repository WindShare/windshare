import { ed25519 } from '@noble/curves/ed25519.js'
import { expect, type Page, test } from '@playwright/test'

import { canonicalRelayDialEndpoint } from '../../src/network/contracts/relay-endpoint'
import { PairingCode } from '../../src/pairing/code'
import { pairingContext, RECEIVER_IDENTITY, SENDER_IDENTITY } from '../../src/pairing/context'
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
  // Only the Playwright host sees this test sender and the known scalar.
  // The browser samples its own ephemeral scalar with production randomness.
  const w = BigInt('0x' + String(vector.wBigEndian))
  const y = 0x304n
  const { Point } = ed25519
  const m = Point.fromHex('d048032c6ea0b6d697ddc2e86bda85a33adac920f1bf18e1b0c6d166a5cecdaf')
  const n = Point.fromHex('d3bfb518f44f3430f29d0c92af503865a1ed3281dc69b35dd868ba85f886c4ab')
  const pB = Point.BASE.multiply(y).add(n.multiply(w)).toBytes()

  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const attempt = await page.evaluateHandle(async ({ service, digits, peer }) => {
    const codePath = '/src/pairing/code.ts'
    const contextPath = '/src/pairing/context.ts'
    const receiverPath = '/src/pairing/receiver.ts'
    const { PairingCode } = await import(codePath) as typeof import('../../src/pairing/code')
    const { pairingContext } = await import(contextPath) as typeof import('../../src/pairing/context')
    const { startReceiver } = await import(receiverPath) as typeof import('../../src/pairing/receiver')
    const code = new PairingCode(digits)
    const ctx = await pairingContext(service, code.slot())
    const controller = new AbortController()
    const cancelled = startReceiver(ctx, code, controller.signal)
    controller.abort()
    const aborted = await cancelled.then(() => false, error => error === controller.signal.reason)

    const { pA, receiver } = await startReceiver(ctx, code, new AbortController().signal)
    const { cA, delivery } = await receiver.initiate(Uint8Array.from(peer))
    return { aborted, pA, cA, delivery }
  }, { service, digits, peer: [...pB] })
  const { aborted, point, proof } = await attempt.evaluate(({ aborted, pA, cA }) =>
    ({ aborted, point: [...pA], proof: [...cA] }))
  expect(aborted).toBe(true)

  const pA = Uint8Array.from(point)
  const shared = Point.fromBytes(pA).subtract(m.multiply(w)).multiply(8n * y).toBytes()
  const encoder = new TextEncoder()
  const transcript = new Transcript(
    { identity: encoder.encode(RECEIVER_IDENTITY), publicPoint: pA },
    { identity: encoder.encode(SENDER_IDENTITY), publicPoint: pB },
    shared, Buffer.from(String(vector.wBigEndian), 'hex'),
  )
  const ctx = await pairingContext(service, new PairingCode(digits).slot())
  const { cB, key } = await respond(transcript, ctx.confirmationAAD, Uint8Array.from(proof))
  const link = portable('mixed-routes')
  const ke = key.takeBytes()
  const payload = seal(ke, cB, link.bytes)
  // Keep the ciphertext on the sender until the browser proves possession
  // of the recovery key using only the repeated confirmation.
  const ready = await attempt.evaluateHandle(async ({ delivery }, proof) => {
    if (!proof) return { delivery, request: undefined }
    const recovery = await delivery.beginRecovery(Uint8Array.from(proof))
    return { delivery: recovery, request: [...await recovery.request()] }
  }, frame === 'lost' ? [...cB] : null)
  if (frame === 'lost') {
    expect(await ready.evaluate(({ request }) => request)).toEqual([...senderRecoveryRequest(ke, cB, 1)])
  }
  const result = await ready.evaluate(async ({ delivery }, payload) => {
    const opened = await delivery.open(Uint8Array.from(payload))
    let capability!: import('../../src/crypto/suite02-link').Suite02CapabilityLink
    opened.accept(value => {
      capability = value
      return true
    })
    const receipt = await opened.receipt()
    opened.destroy()
    return { shareId: capability.shareId, relays: capability.relays, aliases: capability.nodeAliases, receipt: [...receipt] }
  }, [...payload])
  expect(result.receipt).toEqual([...senderReceipt(ke, cB, payload)])
  expect(result.shareId).toBe(link.shareId)
  expect(result.relays.map(canonicalRelayDialEndpoint)).toEqual(link.dialEndpoints)
  expect(result.aliases).toEqual(link.nodeAliases)
}
