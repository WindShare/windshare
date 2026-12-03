import { describe, expect, it, vi } from 'vitest'
import {
  captureLocation,
  inspectLocation,
  observeExternalHandoffLocation,
  observeLocation,
} from '../../src/ui/capability/location'
import { PORTAL_SECTIONS } from '../../src/ui/portal/navigation'

describe('document capability intake', () => {
  it('preserves every portal anchor at startup and during same-document navigation', () => {
    for (const section of Object.values(PORTAL_SECTIONS)) {
      const port = locationPort(`https://receiver.invalid/s/share#${section.id}`)
      const accepted = vi.fn()
      expect(captureLocation(port).capabilityInput).toBeNull()
      const close = observeLocation(port, accepted)
      port.dispatchEvent(new Event('hashchange'))
      expect(port.location.href).toContain(`#${section.id}`)
      expect(accepted).not.toHaveBeenCalled()
      expect(port.history.replaceState).not.toHaveBeenCalled()
      close()
    }
  })

  it('erases each incoming capability before handoff and consumes queued events only once', () => {
    const port = locationPort('https://receiver.invalid/s/share')
    const accepted = vi.fn((captured: ReturnType<typeof captureLocation>) => {
      expect(new URL(port.location.href).hash).toBe('')
      expect(captured.capabilityInput).toBe('https://receiver.invalid/s/share#new-key')
    })
    const close = observeLocation(port, accepted)
    port.location.href += '#old-key'
    // The browser can queue multiple events before the application handles the latest URL.
    port.location.href = 'https://receiver.invalid/s/share#new-key'
    port.dispatchEvent(new Event('hashchange'))
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).toHaveBeenCalledTimes(1)
    expect(port.history.state).toEqual({ scroll: 'preserved' })
    close()
    port.location.href += '#after-dispose'
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).toHaveBeenCalledTimes(1)
  })

  it('captures a persisted bfcache page location while ignoring non-persisted pageshow and empty fragments', () => {
    const port = locationPort('https://receiver.invalid/s/share')
    const accepted = vi.fn()
    const close = observeLocation(port, accepted)
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).not.toHaveBeenCalled()
    port.location.href += '#restored-key'
    port.dispatchEvent(pageTransitionEvent('pageshow', false))
    expect(accepted).not.toHaveBeenCalled()
    expect(port.location.href).toBe('https://receiver.invalid/s/share#restored-key')
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).toHaveBeenCalledTimes(1)
    close()
    port.location.href += '#closed'
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).toHaveBeenCalledTimes(1)
  })

  it('consumes diagnostic activation before connection without changing relay hints or keys', () => {
    const input = 'https://receiver.invalid/s/share?r=https%3A%2F%2Fa.example&r=https%3A%2F%2Fb.example&trace=1#secret-key'
    const port = locationPort(input)
    const captured = captureLocation(port)
    expect(captured.diagnosticsRequested).toBe(true)
    expect(captured.capabilityInput).toBe(input)
    const sanitized = new URL(port.location.href)
    expect(sanitized.searchParams.has('trace')).toBe(false)
    expect(sanitized.searchParams.getAll('r')).toEqual(['https://a.example', 'https://b.example'])
    expect(sanitized.hash).toBe('')
    expect(captureLocation(port).diagnosticsRequested).toBe(false)
  })

  it('preserves portal anchors while consuming an activation request', () => {
    const port = locationPort('https://receiver.invalid/?trace=1#features')
    expect(captureLocation(port)).toMatchObject({ capabilityInput: null, diagnosticsRequested: true })
    expect(port.location.href).toBe('https://receiver.invalid/#features')
  })

  it.each(['0', 'true', 'yes', ''])('does not enable capture for trace=%s', value => {
    const port = locationPort('https://receiver.invalid/?trace=' + value)
    expect(captureLocation(port).diagnosticsRequested).toBe(false)
  })

  it('skips capability capture for fragments on the donate route', () => {
    for (const url of ['https://receiver.invalid/donate#section', 'https://receiver.invalid/donate/#kofi']) {
      const port = locationPort(url)
      expect(captureLocation(port).capabilityInput).toBeNull()
      expect(port.history.replaceState).not.toHaveBeenCalled()
    }
  })

  it('keeps credential erasure authoritative when an observer fails', () => {
    const port = locationPort('https://receiver.invalid/s/share#invalid-key')
    const captured = captureLocation(port, { onSecurityMilestone: () => { throw new Error('observer failed') } })
    expect(captured.capabilityInput).not.toBeNull()
    expect(new URL(port.location.href).hash).toBe('')
  })

  it('preserves share fragments and trace params during external browser handoff inspection', () => {
    const input = 'https://receiver.invalid/s/share?trace=1#keep-for-system-browser'
    const port = locationPort(input)
    const inspected = inspectLocation(port.location.href)
    expect(inspected).toEqual({
      capabilityInput: input,
      pageUrl: 'https://receiver.invalid/s/share',
      diagnosticsRequested: true,
    })
    expect(port.location.href).toBe(input)
    expect(port.history.replaceState).not.toHaveBeenCalled()

    const accepted = vi.fn()
    const close = observeExternalHandoffLocation(port, accepted)
    port.location.href = 'https://receiver.invalid/s/share#second-key'
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).toHaveBeenLastCalledWith({
      capabilityInput: 'https://receiver.invalid/s/share#second-key',
      pageUrl: 'https://receiver.invalid/s/share',
      diagnosticsRequested: false,
    })
    expect(port.location.href).toBe('https://receiver.invalid/s/share#second-key')
    expect(port.history.replaceState).not.toHaveBeenCalled()

    port.location.href = 'https://receiver.invalid/'
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).toHaveBeenLastCalledWith({
      capabilityInput: null,
      pageUrl: 'https://receiver.invalid/',
      diagnosticsRequested: false,
    })
    close()
  })

  it('ignores non-persisted and unchanged bfcache pageshow while preserving hashchange after replaceState', () => {
    const port = locationPort('https://receiver.invalid/')
    const accepted = vi.fn()
    const close = observeExternalHandoffLocation(port, accepted)

    // Initial load pageshow (persisted: false) must neither duplicate startup nor wipe a cross-origin handoff.
    port.dispatchEvent(pageTransitionEvent('pageshow', false))
    expect(accepted).not.toHaveBeenCalled()

    // Restoring the exact frozen URL from bfcache (e.g. portal '/' during a cross-origin submitKey handoff) is a no-op.
    port.dispatchEvent(pageTransitionEvent('pagehide', true))
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).not.toHaveBeenCalled()

    // Same-origin submitKey mutates location via replaceState without firing hashchange.
    port.history.replaceState(port.history.state, '', 'https://receiver.invalid/s/share#synced-key')

    // A bfcache round-trip on the replaceState-updated URL must not emit a duplicate handoff inspection.
    port.dispatchEvent(pageTransitionEvent('pagehide', true))
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).not.toHaveBeenCalled()

    // Clearing the fragment back to the initial '/' after replaceState must still notify via hashchange.
    port.location.href = 'https://receiver.invalid/'
    port.dispatchEvent(new Event('hashchange'))
    expect(accepted).toHaveBeenCalledTimes(1)
    expect(accepted).toHaveBeenLastCalledWith({
      capabilityInput: null,
      pageUrl: 'https://receiver.invalid/',
      diagnosticsRequested: false,
    })

    // A bfcache restore that lands on a different URL than the frozen one still notifies.
    port.dispatchEvent(pageTransitionEvent('pagehide', true))
    port.location.href = 'https://receiver.invalid/s/share#restored-from-bfcache'
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).toHaveBeenCalledTimes(2)
    expect(accepted).toHaveBeenLastCalledWith({
      capabilityInput: 'https://receiver.invalid/s/share#restored-from-bfcache',
      pageUrl: 'https://receiver.invalid/s/share',
      diagnosticsRequested: false,
    })

    close()
    port.dispatchEvent(pageTransitionEvent('pagehide', true))
    port.location.href = 'https://receiver.invalid/s/share#after-close'
    port.dispatchEvent(pageTransitionEvent('pageshow', true))
    expect(accepted).toHaveBeenCalledTimes(2)
  })
})

function pageTransitionEvent(type: 'pagehide' | 'pageshow', persisted: boolean): Event {
  return Object.assign(new Event(type), { persisted })
}

function locationPort(href: string) {
  const events = new EventTarget()
  const location = { href }
  return {
    location,
    history: {
      state: { scroll: 'preserved' },
      replaceState: vi.fn((_state: unknown, _unused: string, url: string | URL | null | undefined) => {
        location.href = String(url)
      }),
    },
    addEventListener: events.addEventListener.bind(events) as Window['addEventListener'],
    removeEventListener: events.removeEventListener.bind(events) as Window['removeEventListener'],
    dispatchEvent: events.dispatchEvent.bind(events),
  } as unknown as Window & { history: { replaceState: ReturnType<typeof vi.fn> } }
}
