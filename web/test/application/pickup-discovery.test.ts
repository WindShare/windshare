import { afterEach, describe, expect, it, vi } from 'vitest'
import { pickupIntent } from '../../src/application/browser-share/pickup-handoff'
import { receivePickup } from '../../src/application/pickup/client'
import { PairingCode } from '../../src/pairing/code'
import { deferred } from './receive-coordinator-fixture'

const page = 'https://node.example/Team/p?source=bookmark#private'
const code = new PairingCode('012 345 678')

function submit(fetch: typeof globalThis.fetch, pageURL = page) {
  const controller = new AbortController()
  const record = vi.fn()
  const intent = pickupIntent(controller, { canAcceptCapability: () => true, acceptCapability: () => false }, vi.fn(), record)
  const start = vi.fn(async () => { throw new Error('worker unavailable') })
  const socketFactory = vi.fn()
  const result = receivePickup(intent, pageURL, code, { fetch, start, socketFactory })
  return { result, controller, start, socketFactory, record }
}

afterEach(() => { vi.useRealTimers() })

describe('on-demand pickup discovery', () => {
  it('uses a single pinned service on both official sites without a lookup', async () => {
    const request = vi.fn()
    for (const url of ['https://ws.ourworld.top/', 'https://windshare.cc/p']) {
      const flow = submit(request, url)
      await flow.result
      expect(flow.start).toHaveBeenCalledWith(expect.objectContaining({
        endpoint: expect.objectContaining({ baseURL: 'https://api.ourworld.top/v1/pairing' }),
      }), code, expect.any(AbortSignal))
    }
    expect(request).not.toHaveBeenCalled()
  })

  it('sends only a credential-free same-origin lookup and selects the exact frontend mount', async () => {
    const request = vi.fn(async () => Response.json({ pairing: { '/Team': '/edge/v2/pairing', '/': '/wrong' } }))
    const flow = submit(request)
    await flow.result
    expect(request).toHaveBeenCalledExactlyOnceWith('https://node.example/.well-known/windshare', {
      signal: expect.any(AbortSignal), credentials: 'omit', mode: 'same-origin', cache: 'no-store',
      redirect: 'error', referrerPolicy: 'no-referrer',
    })
    expect(flow.start).toHaveBeenCalledWith(expect.objectContaining({
      endpoint: expect.objectContaining({ baseURL: 'https://node.example/edge/v2/pairing' }),
    }), code, expect.any(AbortSignal))
    expect(JSON.stringify(flow.record.mock.calls)).not.toContain(code.digits())
  })

  it('never falls back or starts authentication on missing, malformed or oversized declarations', async () => {
    for (const response of [
      new Response(null, { status: 404 }), new Response('<html>SPA fallback</html>'),
      Response.json({ pairing: { '/': '/other' } }),
      Response.json({ pairing: { '/Team': '/pair' }, padding: ' '.repeat(64 * 1024) }),
    ]) {
      const request = vi.fn(async () => response)
      const flow = submit(request)
      expect(await flow.result).toEqual({ kind: 'unavailable' })
      expect(flow.start).not.toHaveBeenCalled()
      expect(flow.socketFactory).not.toHaveBeenCalled()
      expect(request).toHaveBeenCalledOnce()
    }
  })

  it('preserves retryable failures without echoing response bodies or transport errors', async () => {
    for (const status of [429, 503, 500, 0]) {
      const flow = submit(async () => {
        if (!status) throw new Error(code.digits())
        return new Response(code.digits(), { status })
      })
      const reason = status === 429 || status === 503 ? 'busy' : 'network'
      expect(await flow.result).toEqual({ kind: 'failed', reason, proofSent: false })
      expect(flow.start).not.toHaveBeenCalled()
      expect(JSON.stringify(flow.record.mock.calls)).not.toContain(code.digits())
    }
  })

  it('cancels slow discovery on edits and timeout, even if a response arrives later', async () => {
    vi.useFakeTimers()
    for (const edit of [true, false]) {
      const pending = deferred<Response>()
      let signal: AbortSignal | null | undefined
      const flow = submit(async (_, options) => {
        signal = options?.signal
        return pending.promise
      })
      if (edit) flow.controller.abort()
      else await vi.runAllTimersAsync()
      expect(await flow.result).toEqual(edit ? { kind: 'cancelled' } : { kind: 'failed', reason: 'timeout', proofSent: false })
      expect(signal?.aborted).toBe(true)
      pending.resolve(Response.json({ pairing: { '/Team': '/v2/pairing' } }))
      await vi.advanceTimersByTimeAsync(0)
      expect(flow.start).not.toHaveBeenCalled()
      expect(flow.socketFactory).not.toHaveBeenCalled()
    }
  })
})
