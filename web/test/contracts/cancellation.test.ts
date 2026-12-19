import { getEventListeners } from 'node:events'
import { describe, expect, it, vi } from 'vitest'
import { linkAbortSignals, withAbortSignals } from '../../src/contracts/cancellation'

describe('linked cancellation', () => {
  it('keeps the first already aborted reason and releases earlier parents', () => {
    const live = new AbortController()
    const first = new Error('first')
    const aborted = AbortSignal.abort(first)

    expect(linkAbortSignals(aborted, AbortSignal.abort()).signal.reason).toBe(first)
    expect(linkAbortSignals(live.signal, aborted).signal.reason).toBe(first)
    expect(getEventListeners(live.signal, 'abort')).toHaveLength(0)
  })

  it('forwards cancellation synchronously and detaches from the other source', () => {
    const session = new AbortController()
    const caller = new AbortController()
    const linked = linkAbortSignals(session.signal, caller.signal)
    caller.abort(null)

    expect(linked.signal.aborted).toBe(true)
    expect(getEventListeners(session.signal, 'abort')).toHaveLength(0)
    session.abort()
    expect(linked.signal.reason).toBeNull()
  })

  it('preserves the first reason if another parent aborts during teardown', () => {
    const caller = new AbortController()
    const session = new AbortController()
    const reason = new DOMException('Cancelled', 'AbortError')
    caller.signal.addEventListener('abort', () => session.abort(new Error('Session closed')), { once: true })
    const linked = linkAbortSignals(session.signal, caller.signal)

    caller.abort(reason)
    expect(linked.signal.reason).toBe(reason)
  })

  it('releases completed work and lets a child time out without cancelling its parent', () => {
    const session = new AbortController()
    const completed = linkAbortSignals(session.signal)
    const pending = linkAbortSignals(session.signal, undefined)
    const timeout = new DOMException('Timed out', 'TimeoutError')

    completed.unlink()
    pending.abort(timeout)
    expect(pending.signal.reason).toBe(timeout)
    expect(session.signal.aborted).toBe(false)
    expect(getEventListeners(session.signal, 'abort')).toHaveLength(0)
    session.abort()
    expect(completed.signal.aborted).toBe(false)
  })
})

describe('cancellation without AbortSignal.any', () => {
  it('releases both parents when work completes or fails', async () => {
    vi.stubGlobal('AbortSignal', class extends EventTarget {})
    const session = new AbortController()
    const caller = new AbortController()
    const sources = [session.signal, caller.signal] as const
    const failure = new Error('Read failed')

    await expect(withAbortSignals(sources, async () => 'done')).resolves.toBe('done')
    for (const source of sources) expect(getEventListeners(source, 'abort')).toHaveLength(0)
    await expect(withAbortSignals(sources, async () => { throw failure })).rejects.toBe(failure)
    for (const source of sources) expect(getEventListeners(source, 'abort')).toHaveLength(0)
  })

  it('detaches synchronously on cancellation even while work is pending', async () => {
    vi.stubGlobal('AbortSignal', class extends EventTarget {})
    const session = new AbortController()
    const caller = new AbortController()
    const reason = new Error('Cancelled')
    await withAbortSignals([session.signal, caller.signal], async signal => {
      caller.abort(reason)
      expect(signal.reason).toBe(reason)
      expect(getEventListeners(session.signal, 'abort')).toHaveLength(0)
      expect(getEventListeners(caller.signal, 'abort')).toHaveLength(0)
    })
  })
})
