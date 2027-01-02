import { describe, expect, it, vi } from 'vitest'
import type { BrowserReceiverGateway } from '../../src/application/browser-share/gateway'
import { CapabilityLifecycle, ShareAccess } from '../../src/application/browser-share/capability-lifecycle'
import type { PickupIntent } from '../../src/application/browser-share/pickup-handoff'
import { concatBytes, encodeBase64Url } from '../../src/crypto/bytes'
import { CryptoError } from '../../src/crypto/errors'
import { parseSuite02CapabilityLink, type Suite02CapabilityLink } from '../../src/crypto/suite02-link'
import { DocumentOwner, type DocumentRuntime } from '../../src/document/owner'
import { PairingCode } from '../../src/pairing/code'
import { deliveryHandoff } from '../../src/pairing/receipt'
import { ReceiverController } from '../../src/ui/controller'
import { expectedReceipt, portable, proofB, receiptKey, sealed } from '../protocol/pairing-fixtures'
import { deferred, waitForController } from '../ui/v2-preview-fixture'

const pageUrl = 'https://other-portal.invalid/mount/p'
const link = portable('implicit-origin').url
const payload = concatBytes([proofB, sealed])

async function offer() {
  const capability = await parseSuite02CapabilityLink(link)
  const delivery = deliveryHandoff(capability, receiptKey.slice(), payload.slice(), crypto.subtle, () => delivery.destroy())
  return { capability, delivery }
}

function documentWith(runtime: Partial<DocumentRuntime> = {}) {
  const record = vi.fn()
  const acceptDiagnostics = vi.fn()
  const loaded: DocumentRuntime = {
    View: () => null, Downloads: () => null,
    loadPickup: () => import('../../src/application/pickup/client'),
    surface: { subscribe: () => () => undefined, getSnapshot: () => 'idle' },
    openLocation: vi.fn(), canAcceptCapability: () => true, acceptCapability: () => false,
    refreshDownloads: async () => undefined, dispose: async () => undefined,
    ...runtime,
  }
  const owner = new DocumentOwner({ pageUrl, load: async () => () => loaded, record, acceptDiagnostics })
  return { owner, loaded, record, acceptDiagnostics }
}

async function prepare(owner: DocumentOwner): Promise<PickupIntent> {
  const prepared = await owner.preparePickup()
  if (prepared.kind !== 'ready') throw new Error(prepared.kind)
  return prepared.intent
}

describe('browser pickup admission', () => {
  it('releases an edited submission while the pickup client is still loading', async () => {
    const loading = deferred<void>()
    const pending = deferred<Awaited<ReturnType<DocumentRuntime['loadPickup']>>>()
    const { owner } = documentWith({ loadPickup: () => { loading.resolve(); return pending.promise } })
    const result = owner.submitPickup('https://example.org/pairing', new PairingCode('000 123 456'))
    await loading.promise
    owner.cancelPickup()
    expect(await result).toEqual({ kind: 'cancelled' })
    const receivePickup = vi.fn()
    pending.resolve({ ...await import('../../src/application/pickup/client'), receivePickup })
    await pending.promise
    expect(receivePickup).not.toHaveBeenCalled()
    await owner.dispose()
  })

  it('keeps a busy receiver out of the pairing client and rechecks admission after loading', async () => {
    const service = 'https://example.org/pairing'
    const code = new PairingCode('000 123 456')
    let busy = true
    const receivePickup = vi.fn()
    const loadPickup = vi.fn(async () => {
      busy = true
      return { ...await import('../../src/application/pickup/client'), receivePickup }
    })
    const { owner } = documentWith({ canAcceptCapability: () => !busy, loadPickup })
    expect(await owner.submitPickup(service, code)).toEqual({ kind: 'blocked' })
    expect(loadPickup).not.toHaveBeenCalled()
    busy = false
    expect(await owner.submitPickup(service, code)).toEqual({ kind: 'blocked' })
    expect(loadPickup).toHaveBeenCalledOnce()
    expect(receivePickup).not.toHaveBeenCalled()
    await owner.dispose()
  })

  it('does not start an exchange in a restricted browser or after a failed runtime load', async () => {
    const options = { pageUrl, load: vi.fn(async () => { throw new Error('offline') }), record: vi.fn(), acceptDiagnostics: vi.fn() }
    const restricted = new DocumentOwner({ ...options, inAppBrowser: { app: 'wechat', platform: 'android' } })
    expect(await restricted.preparePickup()).toEqual({ kind: 'restricted' })
    const unsupported = new DocumentOwner({ ...options, supportsPickup: () => false })
    expect(await unsupported.preparePickup()).toEqual({ kind: 'unavailable' })
    expect(options.load).not.toHaveBeenCalled()
    const normal = new DocumentOwner(options)
    expect(await normal.preparePickup()).toEqual({ kind: 'unavailable' })
    expect(normal.getSnapshot().view).toBe('portal')
    await normal.dispose()
  })

  it('gives a new location precedence while the runtime is loading and after authentication starts', async () => {
    const opened = deferred<void>()
    const { owner, loaded } = documentWith({ openLocation: vi.fn(() => opened.resolve()) })
    const preparing = owner.preparePickup()
    const location = { pageUrl, capabilityInput: link }
    owner.openLocation(location)
    expect(await preparing).toEqual({ kind: 'cancelled' })
    await opened.promise
    expect(loaded.openLocation).toHaveBeenCalledExactlyOnceWith(location)
    const stale = await prepare(owner)
    const current = await prepare(owner)
    const send = vi.fn()
    expect(stale.signal.aborted).toBe(true)
    expect(stale.sendProof(send)).toBe(false)
    owner.openLocation(location)
    expect(current.sendProof(send)).toBe(false)
    expect(send).not.toHaveBeenCalled()
    await owner.dispose()
  })

  it('checks admission before authentication, at the proof write and again at adoption', async () => {
    let busy = true
    const { owner } = documentWith({
      canAcceptCapability: () => !busy,
      acceptCapability: () => !busy,
    })
    expect(await owner.preparePickup()).toEqual({ kind: 'blocked' })
    busy = false
    const first = await prepare(owner)
    const send = vi.fn()
    busy = true
    expect(first.sendProof(send)).toBe(false)
    expect(first.signal.aborted).toBe(true)
    expect(send).not.toHaveBeenCalled()
    busy = false
    const second = await prepare(owner)
    expect(second.sendProof(send)).toBe(true)
    expect(second.sendProof(send)).toBe(false)
    expect(send).toHaveBeenCalledOnce()
    busy = true
    const { capability, delivery } = await offer()
    expect(second.accept(delivery)).toBe(false)
    expect(capability.readSecret.some(Boolean)).toBe(false)
    await expect(delivery.receipt()).rejects.toThrow()
    await owner.dispose()
  })

  it('ends the visit synchronously even if an old disposal is still waiting', async () => {
    const closing = deferred<void>()
    const acceptCapability = vi.fn(() => true)
    const { owner } = documentWith({ acceptCapability, dispose: () => closing.promise })
    const intent = await prepare(owner)
    intent.sendProof(vi.fn())
    const { delivery } = await offer()
    const ending = owner.endAccess()
    expect(owner.getSnapshot()).toMatchObject({ runtime: null, view: 'portal' })
    expect(intent.signal.aborted).toBe(true)
    expect(intent.accept(delivery)).toBe(false)
    expect(acceptCapability).not.toHaveBeenCalled()
    await expect(delivery.receipt()).rejects.toThrow()
    delivery.destroy()
    closing.resolve()
    await ending
  })

  it('does not acknowledge a visit cancelled synchronously by a joining subscriber', async () => {
    const join = vi.fn<BrowserReceiverGateway['join']>()
    const controller = new ReceiverController({ join })
    const { owner } = documentWith({
      acceptCapability: authority => controller.acceptCapability(authority),
      dispose: () => controller.dispose(),
    })
    controller.subscribe(() => {
      if (controller.getSnapshot().phase === 'joining') controller.cancelJoin()
    })
    const intent = await prepare(owner)
    intent.sendProof(vi.fn())
    const { delivery, capability } = await offer()
    expect(intent.accept(delivery)).toBe(false)
    await expect(delivery.receipt()).rejects.toThrow()
    expect(capability.readSecret.some(Boolean)).toBe(false)
    expect(join).not.toHaveBeenCalled()
    await owner.dispose()
  })
})

describe('independent share authority', () => {
  it('allows WSP5 before JOIN completes, replays only the receipt and retries with an intact key', async () => {
    const { capability, delivery } = await offer()
    const expected = capability.readSecret.slice()
    const failure = deferred<never>()
    const second = deferred<void>()
    const copies: Suite02CapabilityLink[] = []
    const rawSecret = encodeBase64Url(expected)
    const join = vi.fn<BrowserReceiverGateway['join']>(async copy => {
      const issued = await copy()
      copies.push(issued)
      if (copies.length === 1) {
        issued.readSecret.fill(0)
        issued.pkHash.fill(0)
        return failure.promise
      }
      second.resolve()
      throw new Error('transient')
    })
    const recordFailure = vi.fn()
    const controller = new ReceiverController({ join }, { recordFailure })
    const { owner, record, acceptDiagnostics, loaded } = documentWith({
      surface: controller.presentation.surface,
      canAcceptCapability: () => controller.canAcceptCapability(),
      acceptCapability: authority => controller.acceptCapability(authority),
      dispose: () => controller.dispose(),
    })
    const intent = await prepare(owner)
    intent.sendProof(vi.fn())
    expect(intent.accept(delivery)).toBe(true)
    expect(owner.getSnapshot().view).toBe('receiver')
    expect(await delivery.receipt()).toEqual(expectedReceipt)
    expect(await delivery.replayReceipt(payload)).toEqual(expectedReceipt)
    expect(intent.accept(delivery)).toBe(false)
    delivery.destroy()
    expect(join).toHaveBeenCalledOnce()
    const milestones = record.mock.calls.map(([event]) => event).filter(event => event.transition.startsWith('pickup-'))
    expect(new Set(milestones.map(event => event.intentId)).size).toBe(1)
    expect(milestones.map(event => event.transition)).toEqual(['pickup-ready', 'pickup-proof-sent', 'pickup-accepted'])
    expect(acceptDiagnostics).not.toHaveBeenCalled()
    expect(loaded.openLocation).not.toHaveBeenCalled()
    failure.reject(new Error(`connection failed ${rawSecret} ${new URL(link).hash}`))
    await waitForController(controller, snapshot => snapshot.phase === 'failed')
    const visible = JSON.stringify([controller.getSnapshot().error, record.mock.calls, recordFailure.mock.calls])
    expect(visible).not.toContain(rawSecret)
    expect(visible).not.toContain(new URL(link).hash.slice(1))
    expect(controller.canRetryJoin).toBe(true)
    controller.retryJoin()
    controller.retryJoin()
    await second.promise
    expect(join).toHaveBeenCalledTimes(2)
    expect(copies[1]).toEqual(capability)
    expect(copies[1]!.readSecret).toEqual(expected)
    expect(copies[1]!.readSecret).not.toBe(capability.readSecret)
    await waitForController(controller, snapshot => snapshot.phase === 'failed')
    const ending = owner.endAccess()
    expect(capability.readSecret.some(Boolean)).toBe(false)
    expect(controller.canRetryJoin).toBe(false)
    await ending
  })

  it('keeps redaction scoped to the committed share through rollback and drops stale authority', async () => {
    const lifecycle = new CapabilityLifecycle()
    const original = ShareAccess.fromInput(link, pageUrl)
    lifecycle.stage(original)
    const first = await original.copyForJoin()
    lifecycle.commit(original)
    await expect(original.copyForJoin()).rejects.toThrow()
    expect(first.readSecret.some(Boolean)).toBe(true)
    const capability = await parseSuite02CapabilityLink(link)
    const candidate = ShareAccess.adopt(capability)
    lifecycle.stage(candidate)
    expect(await candidate.fingerprint).toEqual(await original.fingerprint)
    lifecycle.discard()
    expect(capability.readSecret.some(Boolean)).toBe(false)
    expect(lifecycle.publicError(new Error(link))).not.toContain(new URL(link).origin)
    lifecycle.clear()
    expect(original.redactor.redactText(link)).toBe(link)
    first.readSecret.fill(0)
  })

  it('withdraws unclaimed and retryable copies on replacement, dismissal and terminal rejection', async () => {
    const issued: Parameters<BrowserReceiverGateway['join']>[0][] = []
    const controller = new ReceiverController({
      join: async copy => {
        issued.push(copy)
        if (issued.length === 3) throw new CryptoError('malformed-link', 'rejected')
        throw new Error('temporary failure')
      },
    })
    const first = await parseSuite02CapabilityLink(link)
    expect(controller.acceptCapability(first)).toBe(true)
    await waitForController(controller, snapshot => snapshot.phase === 'failed')
    const next = await parseSuite02CapabilityLink(link)
    expect(controller.acceptCapability(next)).toBe(true)
    expect(first.readSecret.some(Boolean)).toBe(false)
    await expect(issued[0]!()).rejects.toThrow()
    await waitForController(controller, snapshot => snapshot.phase === 'failed')
    controller.dismissJoinFailure()
    expect(next.readSecret.some(Boolean)).toBe(false)
    expect(controller.canRetryJoin).toBe(false)
    await expect(issued[1]!()).rejects.toThrow()
    const invalid = await parseSuite02CapabilityLink(link)
    expect(controller.acceptCapability(invalid)).toBe(true)
    await waitForController(controller, snapshot => snapshot.phase === 'failed')
    expect(invalid.readSecret.some(Boolean)).toBe(false)
    expect(controller.canRetryJoin).toBe(false)
    await controller.dispose()
  })
})
