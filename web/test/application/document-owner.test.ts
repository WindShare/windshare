import { describe, expect, it, vi } from 'vitest'
import type { BrowserReceiverGateway } from '../../src/application/browser-share/gateway'
import { CryptoError } from '../../src/crypto/errors'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { syncHandoffLocation } from '../../src/document/in-app-browser'
import { DocumentOwner, type DocumentRuntime, type ReceiverSurfaceState } from '../../src/document/owner'
import { inspectLocation, observeExternalHandoffLocation } from '../../src/ui/capability/location'
import { ReceiverController } from '../../src/ui/controller'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
function runtime(initialSurface: ReceiverSurfaceState = 'active'): DocumentRuntime {
  return { View: () => null, Downloads: () => null,
    loadPickup: vi.fn(),
    canAcceptCapability: () => true, acceptCapability: vi.fn(() => true),
    surface: { subscribe: () => () => undefined, getSnapshot: () => initialSurface },
    openLocation: vi.fn(), refreshDownloads: vi.fn(async () => undefined), dispose: vi.fn(async () => undefined) }
}
const location = (capabilityInput: string | null) => ({ capabilityInput, pageUrl: 'https://receiver.test/' })

describe('document runtime ownership', () => {
  it('keeps the landing page unloaded and coalesces downloads with the latest incoming share', async () => {
    const module = deferred<() => DocumentRuntime>()
    const load = vi.fn(() => module.promise)
    const loaded = runtime()
    const owner = new DocumentOwner({ pageUrl: location(null).pageUrl, load, acceptDiagnostics: vi.fn(), record: vi.fn() })
    owner.openLocation(location(null))
    expect(load).not.toHaveBeenCalled()
    owner.setDownloadsOpen(true)
    owner.openLocation(location('first'))
    owner.openLocation(location('latest'))
    await Promise.resolve()
    expect(load).toHaveBeenCalledTimes(1)
    module.resolve(() => loaded)
    await vi.waitFor(() => expect(owner.getSnapshot().runtime).toBe(loaded))
    expect(loaded.openLocation).toHaveBeenCalledExactlyOnceWith(location('latest'))
    expect(loaded.refreshDownloads).toHaveBeenCalledTimes(1)
    expect(owner.getSnapshot().downloadsOpen).toBe(true)
    // Duplicate open while already open is a no-op; closing and reopening refreshes again.
    owner.setDownloadsOpen(true)
    expect(loaded.refreshDownloads).toHaveBeenCalledTimes(1)
    owner.setDownloadsOpen(false)
    owner.setDownloadsOpen(true)
    expect(loaded.refreshDownloads).toHaveBeenCalledTimes(2)
    await owner.dispose()
    expect(loaded.dispose).toHaveBeenCalledTimes(1)
  })

  it('retries the captured capability in memory after module failure', async () => {
    const loaded = runtime()
    const load = vi.fn<() => Promise<() => DocumentRuntime>>()
      .mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(() => loaded)
    const events: unknown[] = []
    const owner = new DocumentOwner({ pageUrl: location(null).pageUrl, load, acceptDiagnostics: vi.fn(), record: event => events.push(event) })
    owner.openLocation(location('erased-fragment'))
    await vi.waitFor(() => expect(owner.getSnapshot().failed).toBe(true))
    expect(owner.getSnapshot().view).toBe('opening')
    owner.retry()
    await vi.waitFor(() => expect(owner.getSnapshot().runtime).toBe(loaded))
    expect(loaded.openLocation).toHaveBeenCalledExactlyOnceWith(location('erased-fragment'))
    expect(events).toContainEqual(expect.objectContaining({ attempt: 2, intentId: 1, transition: 'ready' }))
    expect(JSON.stringify(events)).not.toContain('erased-fragment')
    await owner.dispose()
  })

  it('cannot recreate receiver ownership when a module resolves after document exit', async () => {
    const module = deferred<() => DocumentRuntime>()
    const create = vi.fn(() => runtime())
    const owner = new DocumentOwner({ pageUrl: location(null).pageUrl, load: () => module.promise, acceptDiagnostics: vi.fn(), record: vi.fn() })
    owner.openLocation(location('share'))
    await Promise.resolve()
    await owner.dispose()
    module.resolve(create)
    for (let turn = 0; turn < 8; turn++) await Promise.resolve()
    expect(create).not.toHaveBeenCalled()
    owner.retry()
    owner.setDownloadsOpen(true)
    owner.openLocation(location('another'))
    expect(create).not.toHaveBeenCalled()
  })
})

describe('in-app browser handoff ownership', () => {
  it('short-circuits share links in restricted in-app browsers without loading receiver runtime', async () => {
    const load = vi.fn(() => Promise.resolve(() => runtime()))
    const acceptDiagnostics = vi.fn()
    const events: unknown[] = []
    const browser = { app: 'wechat', platform: 'android' } as const
    const owner = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      inAppBrowser: browser,
      prepareHandoffUrl: url => url.startsWith('https://receiver.test/'),
      load,
      acceptDiagnostics,
      record: event => events.push(event),
    })

    owner.openLocation({ capabilityInput: null, pageUrl: 'https://receiver.test/' })
    expect(owner.getSnapshot().view).toBe('portal')
    expect(load).not.toHaveBeenCalled()

    const shareUrl = 'https://receiver.test/s/abc#secret-fragment'
    owner.openLocation({ capabilityInput: shareUrl, pageUrl: 'https://receiver.test/s/abc', diagnosticsRequested: true })
    expect(owner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      loading: false,
      failed: false,
      runtime: null,
      handoff: { browser, kind: 'share', url: shareUrl, canUseMenuHandoff: true },
    })
    expect(load).not.toHaveBeenCalled()
    expect(acceptDiagnostics).not.toHaveBeenCalled()
    expect(events).toContainEqual(expect.objectContaining({
      attempt: 0,
      intentId: 1,
      transition: 'handoff',
      handoffResolution: 'direct-url',
    }))
    expect(JSON.stringify(events)).not.toContain('secret-fragment')

    // Re-opening the already-active handoff URL is idempotent and must not duplicate telemetry.
    const handoffCountBefore = countHandoffs(events)
    owner.openLocation({ capabilityInput: shareUrl, pageUrl: 'https://receiver.test/s/abc' })
    expect(countHandoffs(events)).toBe(handoffCountBefore)

    // Cross-origin links submitted from the portal still gate cleanly with copy-only handoff.
    const crossKey = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(14), new Uint8Array(16).fill(15))
    const crossUrl = `https://other.test/s/${crossKey.shareId}#${crossKey.encoded}`
    expect(owner.submitReceive(crossUrl)).toBe('accepted')
    expect(owner.getSnapshot().handoff).toEqual({
      browser,
      kind: 'share', url: crossUrl,
      canUseMenuHandoff: false,
    })
    expect(countHandoffs(events)).toBe(handoffCountBefore + 1)
    expect(load).not.toHaveBeenCalled()

    // Clearing the share fragment returns to the portal without touching receiver runtime.
    owner.openLocation({ capabilityInput: null, pageUrl: 'https://receiver.test/' })
    expect(owner.getSnapshot().view).toBe('portal')
    expect(owner.getSnapshot().handoff).toBeNull()

    // Re-entering a share after returning to the portal records a fresh handoff transition.
    owner.openLocation({ capabilityInput: shareUrl, pageUrl: 'https://receiver.test/s/abc' })
    expect(countHandoffs(events)).toBe(handoffCountBefore + 2)
    await owner.dispose()
  })

  it('derives canonical shareId URLs for bare keys in restricted in-app browsers and drops stale async resolutions', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(11), new Uint8Array(16).fill(22))
    const browser = { app: 'wechat', platform: 'ios' } as const
    const load = vi.fn(() => Promise.resolve(() => runtime()))
    const prepareHandoffUrl = vi.fn((url: string) => url.startsWith('https://receiver.test/'))
    const events: unknown[] = []
    const owner = new DocumentOwner({
      pageUrl: 'https://receiver.test/?n=cn1',
      inAppBrowser: browser,
      prepareHandoffUrl,
      load,
      acceptDiagnostics: vi.fn(),
      record: event => events.push(event),
    })

    expect(await owner.submitReceive(`#${key.encoded}`)).toBe('accepted')
    const expectedUrl = `https://receiver.test/${key.shareId}?n=cn1#${key.encoded}`
    expect(owner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      runtime: null,
      handoff: { browser, kind: 'share', url: expectedUrl, canUseMenuHandoff: true },
    })
    expect(prepareHandoffUrl).toHaveBeenCalledWith(expectedUrl)
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff',
      handoffResolution: 'canonical-bare-key',
    }))
    expect(JSON.stringify(events)).not.toContain(key.encoded)
    expect(load).not.toHaveBeenCalled()

    // Clearing the share fragment returns to the portal before testing rejections.
    owner.openLocation({ capabilityInput: null, pageUrl: 'https://receiver.test/?n=cn1' })
    expect(owner.getSnapshot().view).toBe('portal')

    // Donate URLs, fragmentless URLs, portal anchors, backslash URLs, unrelated #anchor URLs,
    // truncated share URLs, and malformed bare keys are all rejected synchronously without
    // touching window.location, loading crypto chunks, or entering handoff.
    prepareHandoffUrl.mockClear()
    expect(owner.submitReceive('https://receiver.test/donate')).toBe('invalid')
    expect(owner.submitReceive('https://receiver.test/donate#secret-donate')).toBe('invalid')
    expect(owner.submitReceive('https://receiver.test/')).toBe('invalid')
    expect(owner.submitReceive('https://receiver.test/#features')).toBe('invalid')
    expect(owner.submitReceive(`https://receiver.test\\${key.shareId}#${key.encoded}`)).toBe('invalid')
    expect(owner.submitReceive('https://github.com/WindShare/windshare#readme')).toBe('invalid')
    expect(owner.submitReceive(`https://receiver.test/#${key.encoded}`)).toBe('invalid')
    expect(owner.submitReceive(`https://receiver.test/${key.shareId}#${key.encoded.slice(0, -2)}`)).toBe('invalid')
    expect(owner.submitReceive('#')).toBe('invalid')
    expect(owner.submitReceive('#cli')).toBe('invalid')
    expect(owner.submitReceive('not-a-valid-key')).toBe('invalid')
    expect(prepareHandoffUrl).not.toHaveBeenCalled()
    expect(owner.getSnapshot().view).toBe('portal')
    expect(owner.getSnapshot().handoff).toBeNull()
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff-rejected',
      handoffRejection: 'donate-route',
    }))
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff-rejected',
      handoffRejection: 'empty-fragment',
    }))
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff-rejected',
      handoffRejection: 'invalid-url',
    }))
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff-rejected',
      handoffRejection: 'malformed-share-id',
    }))
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'handoff-rejected',
      handoffRejection: 'malformed-key',
    }))
    expect(JSON.stringify(events)).not.toContain('secret-donate')
    expect(JSON.stringify(events)).not.toContain(key.encoded.slice(0, -2))
    expect(JSON.stringify(events)).not.toContain('not-a-valid-key')
    await owner.dispose()

    // Non-WebCrypto contexts (e.g. HTTP LAN split-key links) still fall back to fragment handoff.
    const lanUrl = `http://192.168.1.10:8484/${key.shareId}`
    const lanPrepare = vi.fn(() => true)
    const lanOwner = new DocumentOwner({
      pageUrl: lanUrl,
      inAppBrowser: browser,
      prepareHandoffUrl: lanPrepare,
      buildBareKeyHandoffUrl: async () => {
        throw new CryptoError('webcrypto-unavailable', 'WebCrypto is not available')
      },
      load,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    expect(await lanOwner.submitReceive(key.encoded)).toBe('accepted')
    expect(lanOwner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      handoff: { browser, kind: 'share', url: `${lanUrl}#${key.encoded}`, canUseMenuHandoff: true },
    })
    expect(lanPrepare).toHaveBeenCalledWith(`${lanUrl}#${key.encoded}`)
    await lanOwner.dispose()

    // Portal-root bare keys must fail retryably when chunk loading fails rather than committing /#<key>.
    const retryPrepare = vi.fn(() => true)
    const retryEvents: unknown[] = []
    const buildWithRetry = vi.fn<() => Promise<string>>()
      .mockRejectedValueOnce(new TypeError('Failed to fetch dynamically imported module'))
      .mockResolvedValueOnce(`https://receiver.test/${key.shareId}#${key.encoded}`)
    const retryOwner = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      inAppBrowser: browser,
      prepareHandoffUrl: retryPrepare,
      buildBareKeyHandoffUrl: buildWithRetry,
      load,
      acceptDiagnostics: vi.fn(),
      record: event => retryEvents.push(event),
    })
    expect(await retryOwner.submitReceive(key.encoded)).toBe('failed')
    expect(retryOwner.getSnapshot()).toMatchObject({ view: 'portal', handoff: null })
    expect(retryPrepare).not.toHaveBeenCalled()
    expect(retryEvents).toContainEqual(expect.objectContaining({
      transition: 'handoff-failed',
      handoffFailure: 'share-id-resolution-failed',
    }))
    expect(JSON.stringify(retryEvents)).not.toContain(key.encoded)
    expect(await retryOwner.submitReceive(key.encoded)).toBe('accepted')
    expect(retryOwner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      handoff: { browser, kind: 'share', url: `https://receiver.test/${key.shareId}#${key.encoded}`, canUseMenuHandoff: true },
    })
    expect(retryPrepare).toHaveBeenCalledExactlyOnceWith(`https://receiver.test/${key.shareId}#${key.encoded}`)
    await retryOwner.dispose()

    // Portal-root bare keys without WebCrypto require a full share link rather than committing /#<key>.
    const insecurePrepare = vi.fn(() => true)
    const insecureEvents: unknown[] = []
    const insecureOwner = new DocumentOwner({
      pageUrl: new URL('/', lanUrl).href,
      inAppBrowser: browser,
      prepareHandoffUrl: insecurePrepare,
      buildBareKeyHandoffUrl: async () => {
        throw new CryptoError('webcrypto-unavailable', 'WebCrypto is not available')
      },
      load,
      acceptDiagnostics: vi.fn(),
      record: event => insecureEvents.push(event),
    })
    expect(await insecureOwner.submitReceive(key.encoded)).toBe('requires-full-link')
    expect(insecureOwner.getSnapshot()).toMatchObject({ view: 'portal', handoff: null })
    expect(insecurePrepare).not.toHaveBeenCalled()
    expect(insecureEvents).toContainEqual(expect.objectContaining({
      transition: 'handoff-failed',
      handoffFailure: 'webcrypto-unavailable',
    }))
    expect(JSON.stringify(insecureEvents)).not.toContain(key.encoded)
    await insecureOwner.dispose()

    // A stale bare-key resolution superseded by clearing location or disposing must not commit.
    const pendingBare = deferred<string>()
    const prepareStale = vi.fn(() => true)
    const guarded = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      inAppBrowser: browser,
      prepareHandoffUrl: prepareStale,
      buildBareKeyHandoffUrl: () => pendingBare.promise,
      load,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    const staleSubmission = guarded.submitReceive(key.encoded)
    guarded.openLocation({ capabilityInput: null, pageUrl: 'https://receiver.test/' })
    pendingBare.resolve(`https://receiver.test/${key.shareId}#${key.encoded}`)
    expect(await staleSubmission).toBe('ignored')
    expect(guarded.getSnapshot().view).toBe('portal')
    expect(prepareStale).not.toHaveBeenCalled()

    const pendingBeforeDispose = deferred<string>()
    const disposedOwner = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      inAppBrowser: browser,
      prepareHandoffUrl: prepareStale,
      buildBareKeyHandoffUrl: () => pendingBeforeDispose.promise,
      load,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    const disposedSubmission = disposedOwner.submitReceive(key.encoded)
    await disposedOwner.dispose()
    pendingBeforeDispose.resolve(`https://receiver.test/${key.shareId}#${key.encoded}`)
    expect(await disposedSubmission).toBe('ignored')
    expect(prepareStale).not.toHaveBeenCalled()
  })

  it('preserves cross-origin and in-flight bare-key handoffs across pageshow without duplicating startup telemetry', async () => {
    const browser = { app: 'wechat', platform: 'android' } as const

    // Direct-link startup followed by initial non-persisted pageshow and bfcache round-trip records once.
    const directPort = createWindowPort('https://receiver.test/s/abc#direct-secret')
    const directEvents: unknown[] = []
    const directOwner = new DocumentOwner({
      pageUrl: 'https://receiver.test/s/abc',
      inAppBrowser: browser,
      prepareHandoffUrl: shareUrl => syncHandoffLocation(directPort, shareUrl),
      load: vi.fn(() => Promise.resolve(() => runtime())),
      acceptDiagnostics: vi.fn(),
      record: event => directEvents.push(event),
    })
    const stopDirect = observeExternalHandoffLocation(directPort, captured => directOwner.openLocation(captured))
    directOwner.openLocation(inspectLocation(directPort.location.href))
    directPort.dispatchEvent(pageTransition('pageshow', false))
    directPort.dispatchEvent(pageTransition('pagehide', true))
    directPort.dispatchEvent(pageTransition('pageshow', true))
    expect(countHandoffs(directEvents)).toBe(1)
    stopDirect()
    await directOwner.dispose()

    // Portal startup: cross-origin submitReceive survives initial pageshow and bfcache restore,
    // in-flight bare-key submitReceive survives initial pageshow, and hashchange back to '/' still exits handoff.
    const portalPort = createWindowPort('https://receiver.test/')
    const portalEvents: unknown[] = []
    const pendingBare = deferred<string>()
    const portalOwner = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      inAppBrowser: browser,
      prepareHandoffUrl: shareUrl => syncHandoffLocation(portalPort, shareUrl),
      buildBareKeyHandoffUrl: () => pendingBare.promise,
      load: vi.fn(() => Promise.resolve(() => runtime())),
      acceptDiagnostics: vi.fn(),
      record: event => portalEvents.push(event),
    })
    const stopPortal = observeExternalHandoffLocation(portalPort, captured => portalOwner.openLocation(captured))
    portalOwner.openLocation(inspectLocation(portalPort.location.href))

    const crossKey = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(18), new Uint8Array(16).fill(19))
    const crossUrl = `https://other.test/s/${crossKey.shareId}#${crossKey.encoded}`
    const bareKey = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(20), new Uint8Array(16).fill(21))
    const bareUrl = `https://receiver.test/${bareKey.shareId}#${bareKey.encoded}`

    portalOwner.submitReceive(crossUrl)
    expect(portalPort.location.href).toBe('https://receiver.test/')
    portalPort.dispatchEvent(pageTransition('pageshow', false))
    portalPort.dispatchEvent(pageTransition('pagehide', true))
    portalPort.dispatchEvent(pageTransition('pageshow', true))
    expect(portalOwner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      handoff: {
        browser,
        kind: 'share', url: crossUrl,
        canUseMenuHandoff: false,
      },
    })
    expect(countHandoffs(portalEvents)).toBe(1)

    // In-flight bare-key derivation must not be cancelled by a late non-persisted pageshow.
    portalOwner.submitReceive(bareKey.encoded)
    portalPort.dispatchEvent(pageTransition('pageshow', false))
    pendingBare.resolve(bareUrl)
    await vi.waitFor(() => expect(portalOwner.getSnapshot().handoff?.url).toBe(bareUrl))
    expect(portalPort.location.href).toBe(bareUrl)
    expect(countHandoffs(portalEvents)).toBe(2)

    // Bfcache restore on the replaceState-updated URL does not duplicate telemetry.
    portalPort.dispatchEvent(pageTransition('pagehide', true))
    portalPort.dispatchEvent(pageTransition('pageshow', true))
    expect(countHandoffs(portalEvents)).toBe(2)

    // Navigating back to '/' via hashchange still exits handoff to the portal.
    portalPort.location.href = 'https://receiver.test/'
    portalPort.dispatchEvent(new Event('hashchange'))
    expect(portalOwner.getSnapshot().view).toBe('portal')
    expect(portalOwner.getSnapshot().handoff).toBeNull()

    // Non-canonical direct links normalize into handoff.url so location re-inspection stays idempotent.
    const wrappedKey = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(23), new Uint8Array(16).fill(24))
    const normalizedWrappedUrl = `https://receiver.test/s/${wrappedKey.shareId}#${wrappedKey.encoded}`
    const wrappedInput = `HTTPS://RECEIVER.TEST:443/s/${wrappedKey.shareId.slice(0, 8)}\r\n${wrappedKey.shareId.slice(8)}#${wrappedKey.encoded}`
    expect(portalOwner.submitReceive(wrappedInput)).toBe('accepted')
    expect(portalPort.location.href).toBe(normalizedWrappedUrl)
    expect(portalOwner.getSnapshot().handoff).toEqual({
      browser,
      kind: 'share', url: normalizedWrappedUrl,
      canUseMenuHandoff: true,
    })
    const handoffCountAfterNormalized = countHandoffs(portalEvents)
    portalOwner.openLocation(inspectLocation(portalPort.location.href))
    expect(countHandoffs(portalEvents)).toBe(handoffCountAfterNormalized)

    stopPortal()
    await portalOwner.dispose()
  })
})

describe('share recovery routing', () => {
  it('routes bare Suite-02 share URLs to share-recovery and opens submitted capabilities without leaking secrets', async () => {
    const events: unknown[] = []
    const loaded = runtime()
    const sharePageUrl = 'https://receiver.test/AbCdEfGhIjKlMnOp'
    const secretLink = `${sharePageUrl}#super-secret-capability`
    const owner = new DocumentOwner({
      pageUrl: sharePageUrl,
      load: () => Promise.resolve(() => loaded),
      acceptDiagnostics: vi.fn(),
      record: event => events.push(event),
    })

    expect(owner.getSnapshot()).toMatchObject({ view: 'share-recovery', recoveryReason: 'missing-key' })
    owner.openLocation({ capabilityInput: secretLink, pageUrl: sharePageUrl })
    await vi.waitFor(() => expect(owner.getSnapshot()).toMatchObject({ view: 'receiver', recoveryReason: null }))
    expect(events).toContainEqual(expect.objectContaining({
      transition: 'ready',
    }))
    expect(JSON.stringify(events)).not.toContain('super-secret-capability')
    await owner.dispose()
  })

  it('cancels opening while loading or failed without letting stale loads open the share', async () => {
    const sharePageUrl = 'https://receiver.test/AbCdEfGhIjKlMnOp'
    const firstLoad = deferred<() => DocumentRuntime>()
    const firstRuntime = runtime()
    const owner = new DocumentOwner({
      pageUrl: sharePageUrl,
      load: () => firstLoad.promise,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })

    owner.openLocation({ capabilityInput: `${sharePageUrl}#secret`, pageUrl: sharePageUrl })
    expect(owner.getSnapshot().view).toBe('opening')

    owner.cancelOpening()
    expect(owner.getSnapshot()).toMatchObject({
      view: 'share-recovery',
      recoveryReason: 'cancelled',
      loading: false,
      failed: false,
    })

    firstLoad.resolve(() => firstRuntime)
    await Promise.resolve()
    await Promise.resolve()
    expect(firstRuntime.openLocation).not.toHaveBeenCalled()
    expect(owner.getSnapshot()).toMatchObject({ view: 'share-recovery', recoveryReason: 'cancelled' })

    // Keep in-flight downloads loading alive when opening is cancelled while the downloads sheet is open.
    const secondLoad = deferred<() => DocumentRuntime>()
    const secondRuntime = runtime('idle')
    const portalOwner = new DocumentOwner({
      pageUrl: 'https://receiver.test/',
      load: () => secondLoad.promise,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    portalOwner.openLocation({ capabilityInput: `${sharePageUrl}#secret`, pageUrl: 'https://receiver.test/' })
    portalOwner.setDownloadsOpen(true)
    portalOwner.cancelOpening()
    expect(portalOwner.getSnapshot()).toMatchObject({
      view: 'portal',
      recoveryReason: null,
      loading: true,
      downloadsOpen: true,
    })

    secondLoad.resolve(() => secondRuntime)
    await vi.waitFor(() => expect(portalOwner.getSnapshot().runtime).toBe(secondRuntime))
    expect(secondRuntime.openLocation).not.toHaveBeenCalled()
    expect(secondRuntime.refreshDownloads).toHaveBeenCalledTimes(1)
    expect(portalOwner.getSnapshot()).toMatchObject({ view: 'portal', recoveryReason: null })

    // Keep the failed state actionable for an open Downloads sheet instead of stranding it in `unloaded`,
    // and preserve the cancelled recovery reason across retrying the background Downloads load.
    const failedRuntime = runtime('idle')
    const failedLoad = vi.fn<() => Promise<() => DocumentRuntime>>()
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce(() => failedRuntime)
    const failedOwner = new DocumentOwner({
      pageUrl: sharePageUrl,
      load: failedLoad,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    failedOwner.openLocation({ capabilityInput: `${sharePageUrl}#secret`, pageUrl: sharePageUrl })
    await vi.waitFor(() => expect(failedOwner.getSnapshot()).toMatchObject({ view: 'opening', failed: true }))
    failedOwner.setDownloadsOpen(true)
    failedOwner.cancelOpening()
    expect(failedOwner.getSnapshot()).toMatchObject({
      view: 'share-recovery',
      recoveryReason: 'cancelled',
      loading: false,
      failed: true,
      downloadsOpen: true,
      runtime: null,
    })

    failedOwner.retry()
    await vi.waitFor(() => expect(failedOwner.getSnapshot().runtime).toBe(failedRuntime))
    expect(failedRuntime.openLocation).not.toHaveBeenCalled()
    expect(failedRuntime.refreshDownloads).toHaveBeenCalledTimes(1)
    expect(failedOwner.getSnapshot()).toMatchObject({
      view: 'share-recovery',
      recoveryReason: 'cancelled',
      loading: false,
      failed: false,
      downloadsOpen: true,
    })

    await owner.dispose()
    await portalOwner.dispose()
    await failedOwner.dispose()
  })

  it('keeps downloadsOpen and recoveryReason synchronized across opening, receiver, and share-recovery transitions', async () => {
    const listeners = new Set<() => void>()
    let surfaceState: ReceiverSurfaceState = 'idle'
    const setSurfaceState = (next: ReceiverSurfaceState) => {
      surfaceState = next
      for (const listener of listeners) listener()
    }
    const controlledRuntime: DocumentRuntime = {
      ...runtime(),
      surface: {
        subscribe: listener => {
          listeners.add(listener)
          return () => { listeners.delete(listener) }
        },
        getSnapshot: () => surfaceState,
      },
      openLocation: vi.fn(() => setSurfaceState('active')),
    }
    const sharePageUrl = 'https://receiver.test/AbCdEfGhIjKlMnOp'
    const load = deferred<() => DocumentRuntime>()
    const owner = new DocumentOwner({
      pageUrl: sharePageUrl,
      load: () => load.promise,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })

    owner.openLocation({ capabilityInput: `${sharePageUrl}#secret`, pageUrl: sharePageUrl })
    owner.setDownloadsOpen(true)
    expect(owner.getSnapshot()).toMatchObject({ view: 'opening', recoveryReason: null, downloadsOpen: true })

    load.resolve(() => controlledRuntime)
    await vi.waitFor(() => expect(owner.getSnapshot()).toMatchObject({
      view: 'receiver',
      recoveryReason: null,
      downloadsOpen: true,
    }))
    expect(controlledRuntime.refreshDownloads).toHaveBeenCalledTimes(1)

    // Closing Downloads inside the receiver updates the single document owner so returning to
    // share-recovery does not reopen a stale Downloads sheet and carries the runtime exit reason.
    owner.setDownloadsOpen(false)
    expect(owner.getSnapshot()).toMatchObject({ view: 'receiver', downloadsOpen: false })
    setSurfaceState('cancelled')
    expect(owner.getSnapshot()).toMatchObject({
      view: 'share-recovery',
      recoveryReason: 'cancelled',
      downloadsOpen: false,
    })

    // Dismissing a terminal join failure maps to `enter-another` instead of the reload privacy prompt.
    setSurfaceState('active')
    expect(owner.getSnapshot()).toMatchObject({ view: 'receiver', recoveryReason: null })
    setSurfaceState('enter-another')
    expect(owner.getSnapshot()).toMatchObject({
      view: 'share-recovery',
      recoveryReason: 'enter-another',
      downloadsOpen: false,
    })

    // Reopening Downloads after returning to receiver refreshes exactly once per open transition.
    setSurfaceState('active')
    owner.setDownloadsOpen(true)
    expect(owner.getSnapshot()).toMatchObject({ view: 'receiver', recoveryReason: null, downloadsOpen: true })
    expect(controlledRuntime.refreshDownloads).toHaveBeenCalledTimes(2)

    await owner.dispose()
  })

  it('routes bare Suite-02 share URLs to share-recovery in restricted in-app browsers too', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(3), new Uint8Array(16).fill(4))
    const browser = { app: 'wechat', platform: 'ios' } as const
    const sharePageUrl = `https://receiver.test/${key.shareId}`
    const load = vi.fn(() => Promise.resolve(() => runtime()))
    const owner = new DocumentOwner({
      pageUrl: sharePageUrl,
      inAppBrowser: browser,
      prepareHandoffUrl: () => true,
      load,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })

    expect(owner.getSnapshot().view).toBe('share-recovery')
    expect(owner.submitReceive('not-a-valid-key')).toBe('invalid')
    expect(owner.submitReceive(`${sharePageUrl}#truncated`)).toBe('invalid')
    expect(owner.submitReceive('https://github.com/WindShare/windshare#readme')).toBe('invalid')
    expect(owner.getSnapshot().view).toBe('share-recovery')

    expect(await owner.submitReceive(key.encoded)).toBe('accepted')
    expect(owner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      handoff: { browser, kind: 'share', url: `${sharePageUrl}#${key.encoded}`, canUseMenuHandoff: true },
    })
    expect(load).not.toHaveBeenCalled()
    await owner.dispose()
  })

  it('keeps trailing-slash 16-character subpath homepages on the portal and preserves address-bar handoff for truncated in-app links', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(8), new Uint8Array(16).fill(9))
    const browser = { app: 'wechat', platform: 'ios' } as const
    const load = vi.fn(() => Promise.resolve(() => runtime()))

    for (const subpathHome of [
      'https://receiver.test/windshare-portal/',
      'https://receiver.test/my-windshare-app/',
    ]) {
      const normalOwner = new DocumentOwner({
        pageUrl: subpathHome,
        load,
        acceptDiagnostics: vi.fn(),
        record: vi.fn(),
      })
      expect(normalOwner.getSnapshot().view, subpathHome).toBe('portal')
      await normalOwner.dispose()

      const inAppOwner = new DocumentOwner({
        pageUrl: subpathHome,
        inAppBrowser: browser,
        prepareHandoffUrl: () => true,
        load,
        acceptDiagnostics: vi.fn(),
        record: vi.fn(),
      })
      expect(inAppOwner.getSnapshot().view, subpathHome).toBe('portal')
      await inAppOwner.dispose()
    }

    // Opening a truncated share URL directly in WeChat/QQ must still hand off to the
    // external browser rather than silently falling back to share-recovery without an error.
    const sharePageUrl = `https://receiver.test/${key.shareId}`
    const truncatedLink = `${sharePageUrl}#${key.encoded.slice(0, -4)}`
    const truncatedOwner = new DocumentOwner({
      pageUrl: sharePageUrl,
      inAppBrowser: browser,
      prepareHandoffUrl: () => true,
      load,
      acceptDiagnostics: vi.fn(),
      record: vi.fn(),
    })
    truncatedOwner.openLocation({ capabilityInput: truncatedLink, pageUrl: sharePageUrl })
    expect(truncatedOwner.getSnapshot()).toMatchObject({
      view: 'open-in-browser',
      handoff: { browser, kind: 'share', url: truncatedLink, canUseMenuHandoff: true },
    })
    expect(load).not.toHaveBeenCalled()
    await truncatedOwner.dispose()
  })

  it('rejects syntactically invalid form submissions before loading receiver runtime on normal browsers', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(5), new Uint8Array(16).fill(6))
    const loaded = runtime()
    const load = vi.fn(() => Promise.resolve(() => loaded))
    const acceptDiagnostics = vi.fn()
    const sharePageUrl = `https://receiver.test/${key.shareId}`
    const owner = new DocumentOwner({
      pageUrl: sharePageUrl,
      load,
      acceptDiagnostics,
      record: vi.fn(),
    })

    for (const invalidInput of [
      '',
      '   ',
      '002 003 004',
      'not-a-valid-key',
      '#cli',
      'https://receiver.test/',
      'https://receiver.test/#features',
      `https://receiver.test/${key.shareId}`,
      `https://receiver.test/${key.shareId}#${key.encoded.slice(0, -2)}`,
      `https://receiver.test/${key.shareId}?trace=1#invalid-key`,
      'https://github.com/WindShare/windshare#readme',
      `https://receiver.test/#${key.encoded}`,
      `https://receiver.test/donate#${key.encoded}`,
      `https://receiver.test\\${key.shareId}#${key.encoded}`,
      'https://[bad',
      'ftp://receiver.test/AbCdEfGhIjKlMnOp#' + key.encoded,
    ]) {
      expect(owner.submitReceive(invalidInput), invalidInput).toBe('invalid')
    }
    expect(load).not.toHaveBeenCalled()
    expect(acceptDiagnostics).not.toHaveBeenCalled()
    expect(owner.getSnapshot().view).toBe('share-recovery')

    const diagnosticLink = `https://receiver.test/AAAAAAAAAAAAAAAA?trace=1#${key.encoded}`
    expect(owner.submitReceive(diagnosticLink)).toBe('accepted')
    await vi.waitFor(() => expect(owner.getSnapshot().view).toBe('receiver'))
    expect(load).toHaveBeenCalledTimes(1)
    expect(acceptDiagnostics).toHaveBeenCalledWith({
      capabilityInput: diagnosticLink,
      pageUrl: sharePageUrl,
    })
    expect(loaded.openLocation).toHaveBeenCalledExactlyOnceWith({
      capabilityInput: diagnosticLink,
      pageUrl: sharePageUrl,
    })

    expect(owner.submitReceive(`#${key.encoded}`)).toBe('accepted')
    expect(loaded.openLocation).toHaveBeenLastCalledWith({
      capabilityInput: `#${key.encoded}`,
      pageUrl: sharePageUrl,
    })
    await owner.dispose()
  })

  it('hands off opening directly to receiver without publishing an intermediate idle view when ReceiverController surface starts idle', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(9), new Uint8Array(16).fill(10))
    const sharePageUrl = `https://receiver.test/${key.shareId}`
    const shareLink = `${sharePageUrl}#${key.encoded}`
    const scenarios = [
      {
        label: 'direct share route',
        pageUrl: sharePageUrl,
        initialView: 'share-recovery' as const,
        open: (owner: DocumentOwner) => owner.openLocation({ capabilityInput: shareLink, pageUrl: sharePageUrl }),
      },
      {
        label: 'portal submission',
        pageUrl: 'https://receiver.test/',
        initialView: 'portal' as const,
        open: (owner: DocumentOwner) => { expect(owner.submitReceive(shareLink)).toBe('accepted') },
      },
    ] as const

    for (const scenario of scenarios) {
      const load = deferred<() => DocumentRuntime>()
      const gateway = {
        join: vi.fn((_copy, signal?: AbortSignal) => new Promise((_resolve, reject) => {
          signal?.addEventListener('abort', () => reject(signal.reason), { once: true })
        })),
      } as unknown as BrowserReceiverGateway
      const owner = new DocumentOwner({
        pageUrl: scenario.pageUrl,
        load: () => load.promise,
        acceptDiagnostics: vi.fn(),
        record: vi.fn(),
      })
      const observedViews: string[] = []
      const stop = owner.subscribe(() => observedViews.push(owner.getSnapshot().view))

      expect(owner.getSnapshot().view, scenario.label).toBe(scenario.initialView)
      scenario.open(owner)
      expect(observedViews, scenario.label).toEqual(['opening'])

      load.resolve(() => {
        const controller = new ReceiverController(gateway)
        controller.initialize({ capabilityInput: null, pageUrl: scenario.pageUrl })
        expect(controller.presentation.surface.getSnapshot(), scenario.label).toBe('idle')
        return {
          View: () => null,
          Downloads: () => null,
          surface: controller.presentation.surface,
          loadPickup: vi.fn(),
          canAcceptCapability: () => controller.canAcceptCapability(),
          acceptCapability: capability => controller.acceptCapability(capability),
          openLocation: captured => controller.openLocation(captured),
          refreshDownloads: () => controller.refreshDownloads(),
          dispose: () => controller.dispose(),
        }
      })

      await vi.waitFor(() => expect(owner.getSnapshot().view, scenario.label).toBe('receiver'))
      expect(observedViews, scenario.label).toEqual(['opening', 'receiver'])

      stop()
      await owner.dispose()
    }
  })
})

function countHandoffs(events: readonly unknown[]): number {
  return events.filter(
    event => typeof event === 'object' && event !== null && 'transition' in event && event.transition === 'handoff',
  ).length
}

function pageTransition(type: 'pagehide' | 'pageshow', persisted: boolean): Event {
  return Object.assign(new Event(type), { persisted })
}

function createWindowPort(href: string) {
  const events = new EventTarget()
  const location = { href }
  return {
    location,
    history: {
      state: null,
      replaceState: (_state: unknown, _unused: string, url: string | URL | null | undefined) => {
        location.href = String(url)
      },
    },
    addEventListener: events.addEventListener.bind(events) as Window['addEventListener'],
    removeEventListener: events.removeEventListener.bind(events) as Window['removeEventListener'],
    dispatchEvent: events.dispatchEvent.bind(events),
  } as unknown as Window
}
