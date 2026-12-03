import { describe, expect, it, vi } from 'vitest'
import { DocumentOwner, type DocumentRuntime } from '../../src/document/owner'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
function runtime(): DocumentRuntime {
  return { View: () => null, Downloads: () => null,
    surface: { subscribe: () => () => undefined, getSnapshot: () => true },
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
      handoff: { browser, shareUrl, canUseMenuHandoff: true },
    })
    expect(load).not.toHaveBeenCalled()
    expect(acceptDiagnostics).not.toHaveBeenCalled()
    expect(events).toContainEqual(expect.objectContaining({ attempt: 0, intentId: 1, transition: 'handoff' }))
    expect(JSON.stringify(events)).not.toContain('secret-fragment')

    // Cross-origin links submitted from the portal still gate cleanly with copy-only handoff.
    owner.submitKey('https://other.test/s/xyz#cross-secret')
    expect(owner.getSnapshot().handoff).toEqual({
      browser,
      shareUrl: 'https://other.test/s/xyz#cross-secret',
      canUseMenuHandoff: false,
    })
    expect(load).not.toHaveBeenCalled()

    // Clearing the share fragment returns to the portal without touching receiver runtime.
    owner.openLocation({ capabilityInput: null, pageUrl: 'https://receiver.test/' })
    expect(owner.getSnapshot().view).toBe('portal')
    expect(owner.getSnapshot().handoff).toBeNull()
    await owner.dispose()
  })
})
