import { describe, expect, it, vi } from 'vitest'
import type { BrowserReceiverGateway } from '../../src/application/browser-share/gateway'
import {
  createPendingJoinStore,
  PENDING_JOIN_STORAGE_KEY,
  PENDING_JOIN_TTL_MILLISECONDS,
  type PendingJoinStoragePort,
} from '../../src/ui/capability/pending-join'
import { ReceiverController } from '../../src/ui/controller'

function memoryStorage(): PendingJoinStoragePort & { readonly data: Map<string, string> } {
  const data = new Map<string, string>()
  return {
    data,
    getItem: key => data.get(key) ?? null,
    setItem: (key, value) => { data.set(key, value) },
    removeItem: key => { data.delete(key) },
  }
}

describe('pending-join reload recovery store', () => {
  it('restores a pending capability on the same sanitized route and ignores trace/hash differences', () => {
    let now = 1_000
    const storage = memoryStorage()
    const store = createPendingJoinStore(() => storage, () => now)

    store.save('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1&trace=1#secret', 'https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1#secret')
    expect(store.restore('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1')).toBe('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1#secret')
    // Repeated reloads while still connecting continue restoring until explicitly cleared.
    now += 5_000
    expect(store.restore('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1')).toBe('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1#secret')

    store.clear()
    expect(store.restore('https://windshare.test/AbCdEfGhIjKlMnOp?n=hk1')).toBeNull()
  })

  it('evicts mismatched routes, expired records, and malformed storage entries', () => {
    let now = 10_000
    const storage = memoryStorage()
    const store = createPendingJoinStore(() => storage, () => now)

    store.save('https://windshare.test/AbCdEfGhIjKlMnOp', 'https://windshare.test/AbCdEfGhIjKlMnOp#secret')
    expect(store.restore('https://windshare.test/')).toBeNull()
    expect(storage.data.has(PENDING_JOIN_STORAGE_KEY)).toBe(false)

    store.save('https://windshare.test/AbCdEfGhIjKlMnOp', 'https://windshare.test/AbCdEfGhIjKlMnOp#secret')
    now += PENDING_JOIN_TTL_MILLISECONDS + 1
    expect(store.restore('https://windshare.test/AbCdEfGhIjKlMnOp')).toBeNull()
    expect(storage.data.has(PENDING_JOIN_STORAGE_KEY)).toBe(false)

    storage.setItem(PENDING_JOIN_STORAGE_KEY, '{not-json')
    expect(store.restore('https://windshare.test/AbCdEfGhIjKlMnOp')).toBeNull()
    expect(storage.data.has(PENDING_JOIN_STORAGE_KEY)).toBe(false)
  })

  it('degrades silently when sessionStorage throws', () => {
    const throwingStore = createPendingJoinStore(() => { throw new DOMException('Denied', 'SecurityError') })
    expect(() => throwingStore.save('https://windshare.test/AbCdEfGhIjKlMnOp', 'cap')).not.toThrow()
    expect(throwingStore.restore('https://windshare.test/AbCdEfGhIjKlMnOp')).toBeNull()
    expect(() => throwingStore.clear()).not.toThrow()
  })

  it('preserves pending join on pagehide/dispose while clearing on cancel and terminal failure', async () => {
    const storage = memoryStorage()
    const pendingJoin = createPendingJoinStore(() => storage, () => 1_000)
    const pageUrl = 'https://windshare.test/AbCdEfGhIjKlMnOp'
    const capability = `${pageUrl}#secret`

    let rejectJoin!: (error: unknown) => void
    const gateway = {
      join: vi.fn((_input: string, _url: string, signal?: AbortSignal) => new Promise((_resolve, reject) => {
        rejectJoin = reject
        signal?.addEventListener('abort', () => reject(signal.reason), { once: true })
      })),
    } as unknown as BrowserReceiverGateway

    // Disposing during an in-flight join (e.g. browser reload pagehide) must retain the pending capability.
    const reloading = new ReceiverController(gateway, { pendingJoin })
    reloading.openLocation({ capabilityInput: capability, pageUrl })
    await vi.waitFor(() => expect(gateway.join).toHaveBeenCalledTimes(1))
    expect(pendingJoin.restore(pageUrl)).toBe(capability)
    await reloading.dispose()
    expect(pendingJoin.restore(pageUrl)).toBe(capability)

    // Cancelling an in-flight join clears the pending capability immediately.
    const cancelling = new ReceiverController(gateway, { pendingJoin })
    cancelling.openLocation({ capabilityInput: capability, pageUrl })
    await vi.waitFor(() => expect(gateway.join).toHaveBeenCalledTimes(2))
    cancelling.cancelJoin()
    expect(pendingJoin.restore(pageUrl)).toBeNull()
    await cancelling.dispose()

    // Terminal failure clears the pending capability so reloads do not loop on invalid links.
    const failing = new ReceiverController(gateway, { pendingJoin })
    failing.openLocation({ capabilityInput: capability, pageUrl })
    await vi.waitFor(() => expect(gateway.join).toHaveBeenCalledTimes(3))
    rejectJoin(new Error('invalid link'))
    await vi.waitFor(() => expect(failing.getSnapshot().phase).toBe('failed'))
    expect(pendingJoin.restore(pageUrl)).toBeNull()
    await failing.dispose()
  })
})
