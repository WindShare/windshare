import { getEventListeners } from 'node:events'
import { describe, expect, it } from 'vitest'
import { linkAbortSignals } from '../../src/contracts/cancellation'

describe('linked cancellation', () => {
  it('keeps the first already aborted reason and releases earlier parents', () => {
    const live = new AbortController()
    const first = new Error('first')
    const linked = linkAbortSignals(live.signal, AbortSignal.abort(first), AbortSignal.abort())

    expect(linked.signal.reason).toBe(first)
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

  it('releases completed work and lets a child time out without cancelling its parent', () => {
    const session = new AbortController()
    const completed = linkAbortSignals(session.signal)
    const pending = linkAbortSignals(session.signal, undefined)
    const timeout = new DOMException('Timed out', 'TimeoutError')

    completed.close()
    pending.abort(timeout)
    expect(pending.signal.reason).toBe(timeout)
    expect(session.signal.aborted).toBe(false)
    expect(getEventListeners(session.signal, 'abort')).toHaveLength(0)
    session.abort()
    expect(completed.signal.aborted).toBe(false)
  })
})
