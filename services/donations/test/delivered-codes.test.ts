import { describe, expect, it, vi } from 'vitest'
import type { CodeCopy } from '../admin-ui/src/codes/copy'
import {
  DeliveredCodes,
  formatDeliveredCodes,
  selectionCoversBatch,
  type BeforeUnloadGuardEvent,
  type DeliveredCodesCallbacks,
  type DeliveredCodesHost,
  type DeliveredCodesViewPort,
  type PreservedCodesStatus,
} from '../admin-ui/src/codes/delivered-codes'
import { SessionExpiryCoordinator } from '../admin-ui/src/session-expiry'
import type { CreatedCodes } from '../src/model'

interface FakeView extends DeliveredCodesViewPort {
  readonly result: CreatedCodes
  readonly callbacks: DeliveredCodesCallbacks
  readonly statuses: PreservedCodesStatus[]
  readonly localizedCopies: CodeCopy[]
}

function makeCreatedCodes(id = '00000000-0000-4000-8000-000000000001'): CreatedCodes {
  return {
    batch: {
      id,
      plan: 'month',
      code_count: 1,
      max_uses: 1,
      total_used_count: 0,
      expires_at: null,
      revoked: false,
      note: 'Test batch',
      created_at: 1_800_000_000,
    },
    codes: ['WS-0123-4567-89AB-CDEF'],
  }
}

function createHarness(options: { confirmResult?: boolean } = {}) {
  const beforeUnloadListeners = new Set<(event: BeforeUnloadGuardEvent) => void>()
  let confirmResult = options.confirmResult ?? true
  const confirmCalls: string[] = []
  const host: DeliveredCodesHost = {
    confirm: message => {
      confirmCalls.push(message)
      return confirmResult
    },
    addBeforeUnload: listener => {
      beforeUnloadListeners.add(listener)
    },
    removeBeforeUnload: listener => {
      beforeUnloadListeners.delete(listener)
    },
  }

  const createdViews: FakeView[] = []
  const onChange = vi.fn()
  const delivered = new DeliveredCodes<FakeView>({
    locale: 'en',
    onChange,
    host,
    createView: (result, _copy, callbacks) => {
      const view: FakeView = {
        result,
        callbacks,
        statuses: [],
        localizedCopies: [],
        localize: next => view.localizedCopies.push(next),
        setPreservedStatus: status => view.statuses.push(status),
      }
      createdViews.push(view)
      return view
    },
  })

  return {
    delivered,
    onChange,
    createdViews,
    beforeUnloadListeners,
    confirmCalls,
    setConfirmResult: (next: boolean) => {
      confirmResult = next
    },
    dispatchBeforeUnload: () => {
      const preventDefault = vi.fn()
      for (const listener of beforeUnloadListeners) {
        listener({ preventDefault })
      }
      return preventDefault
    },
  }
}

describe('DeliveredCodes lifecycle across passive session expiry and sign-in', () => {
  it('preserves unsaved codes across passive expiry, detaches beforeunload once saved, and ignores duplicate expiry', () => {
    const h = createHarness()
    const first = makeCreatedCodes()
    h.delivered.present(first)

    expect(h.delivered.hasActive()).toBe(true)
    expect(h.delivered.hasUnsaved()).toBe(true)
    expect(h.delivered.isPreserved()).toBe(false)
    expect(h.delivered.workspaceView()).toBe(h.createdViews[0])
    expect(h.delivered.preservedView()).toBeNull()
    expect(h.beforeUnloadListeners.size).toBe(1)
    expect(h.dispatchBeforeUnload()).toHaveBeenCalledTimes(1)

    // Presenting while already active must not overwrite unsaved codes.
    h.delivered.present(makeCreatedCodes('00000000-0000-4000-8000-000000000002'))
    expect(h.createdViews).toHaveLength(1)

    // Passive expiry moves unsaved codes out of workspace into preserved signed-out handoff.
    h.delivered.onSessionExpired()
    expect(h.delivered.hasActive()).toBe(true)
    expect(h.delivered.hasUnsaved()).toBe(true)
    expect(h.delivered.isPreserved()).toBe(true)
    expect(h.delivered.workspaceView()).toBeNull()
    expect(h.delivered.preservedView()).toBe(h.createdViews[0])
    expect(h.createdViews[0]!.statuses).toEqual(['unsaved'])
    expect(h.beforeUnloadListeners.size).toBe(1)

    // Saving on the login screen clears beforeunload and resolves preserved status to saved.
    h.createdViews[0]!.callbacks.onSaved()
    expect(h.delivered.hasUnsaved()).toBe(false)
    expect(h.delivered.isPreserved()).toBe(true)
    expect(h.delivered.preservedView()).toBe(h.createdViews[0])
    expect(h.createdViews[0]!.statuses).toEqual(['unsaved', 'saved'])
    expect(h.beforeUnloadListeners.size).toBe(0)

    // Late/duplicate 401 expiry callbacks after already preserving must not discard the saved panel mid-interaction.
    h.delivered.onSessionExpired()
    expect(h.delivered.preservedView()).toBe(h.createdViews[0])

    // Dismissing after saving requires no confirmation prompt.
    h.createdViews[0]!.callbacks.onDone()
    expect(h.confirmCalls).toHaveLength(0)
    expect(h.delivered.hasActive()).toBe(false)
    expect(h.delivered.preservedView()).toBeNull()
  })

  it('discards already-saved codes immediately on passive session expiry so unattended screens clear cleanly', () => {
    const h = createHarness()
    h.delivered.present(makeCreatedCodes())
    h.createdViews[0]!.callbacks.onSaved()
    expect(h.delivered.hasUnsaved()).toBe(false)
    expect(h.beforeUnloadListeners.size).toBe(0)

    h.delivered.onSessionExpired()
    expect(h.delivered.hasActive()).toBe(false)
    expect(h.delivered.workspaceView()).toBeNull()
    expect(h.delivered.preservedView()).toBeNull()
    expect(h.createdViews[0]!.statuses).toEqual([])
  })

  it('returns still-unsaved preserved codes to workspace on sign-in, and clears saved preserved codes on sign-in', () => {
    const unsavedHarness = createHarness()
    unsavedHarness.delivered.present(makeCreatedCodes())
    unsavedHarness.delivered.onSessionExpired()
    expect(unsavedHarness.delivered.preservedView()).toBe(unsavedHarness.createdViews[0])

    unsavedHarness.delivered.onSignedIn()
    expect(unsavedHarness.delivered.hasUnsaved()).toBe(true)
    expect(unsavedHarness.delivered.isPreserved()).toBe(false)
    expect(unsavedHarness.delivered.workspaceView()).toBe(unsavedHarness.createdViews[0])
    expect(unsavedHarness.delivered.preservedView()).toBeNull()
    expect(unsavedHarness.createdViews[0]!.statuses).toEqual(['unsaved', 'none'])
    expect(unsavedHarness.beforeUnloadListeners.size).toBe(1)

    const savedHarness = createHarness()
    savedHarness.delivered.present(makeCreatedCodes())
    savedHarness.delivered.onSessionExpired()
    savedHarness.createdViews[0]!.callbacks.onSaved()

    savedHarness.delivered.onSignedIn()
    expect(savedHarness.delivered.hasActive()).toBe(false)
    expect(savedHarness.delivered.workspaceView()).toBeNull()
    expect(savedHarness.delivered.preservedView()).toBeNull()
    expect(savedHarness.beforeUnloadListeners.size).toBe(0)
  })

  it('guards unsaved dismissal with confirmation, discards unconditionally on manual sign-out, and propagates locale changes', () => {
    const h = createHarness({ confirmResult: false })
    h.delivered.present(makeCreatedCodes())
    h.delivered.onSessionExpired()

    h.delivered.setLocale('zh-CN')
    h.delivered.setLocale('zh-CN')
    expect(h.createdViews[0]!.localizedCopies).toHaveLength(1)

    // Cancelling confirmation keeps preserved unsaved codes intact.
    h.createdViews[0]!.callbacks.onDone()
    expect(h.confirmCalls).toHaveLength(1)
    expect(h.delivered.hasUnsaved()).toBe(true)
    expect(h.beforeUnloadListeners.size).toBe(1)

    // Confirming dismissal clears codes and detaches beforeunload.
    h.setConfirmResult(true)
    h.createdViews[0]!.callbacks.onDone()
    expect(h.confirmCalls).toHaveLength(2)
    expect(h.delivered.hasActive()).toBe(false)
    expect(h.beforeUnloadListeners.size).toBe(0)

    // Explicit confirmed manual sign-out discards unsaved codes without prompting again.
    h.delivered.present(makeCreatedCodes('00000000-0000-4000-8000-000000000003'))
    expect(h.delivered.hasUnsaved()).toBe(true)
    expect(h.beforeUnloadListeners.size).toBe(1)
    h.delivered.discard()
    expect(h.delivered.hasActive()).toBe(false)
    expect(h.beforeUnloadListeners.size).toBe(0)
  })
})

describe('selectionCoversBatch whole-batch manual copy check', () => {
  const singleBatch = formatDeliveredCodes(['WS-0123-4567-89AB-CDEF'])
  const multiBatch = formatDeliveredCodes([
    'WS-0123-4567-89AB-CDEF',
    'WS-1111-2222-3333-4444',
    'WS-5555-6666-7777-8888',
  ])

  it('acknowledges full single-code and multi-code selections including platform line endings', () => {
    expect(selectionCoversBatch('WS-0123-4567-89AB-CDEF', singleBatch)).toBe(true)
    expect(selectionCoversBatch('WS-0123-4567-89AB-CDEF\n', singleBatch)).toBe(true)
    expect(selectionCoversBatch(multiBatch, multiBatch)).toBe(true)
    expect(
      selectionCoversBatch(
        'WS-0123-4567-89AB-CDEF\r\nWS-1111-2222-3333-4444\r\nWS-5555-6666-7777-8888\r\n',
        multiBatch,
      ),
    ).toBe(true)
    expect(selectionCoversBatch(`Header\n${multiBatch}\nFooter`, multiBatch)).toBe(true)
  })

  it('rejects empty, truncated, single-segment, and partial multi-code selections', () => {
    expect(selectionCoversBatch(null, singleBatch)).toBe(false)
    expect(selectionCoversBatch(undefined, singleBatch)).toBe(false)
    expect(selectionCoversBatch('', singleBatch)).toBe(false)
    expect(selectionCoversBatch('0123', singleBatch)).toBe(false)
    expect(selectionCoversBatch('WS-0123-4567-89AB-CDE', singleBatch)).toBe(false)
    expect(selectionCoversBatch('WS-0123-4567-89AB-CDEF', multiBatch)).toBe(false)
    expect(selectionCoversBatch('WS-0123-4567-89AB-CDEF\nWS-1111-2222-3333-4444', multiBatch)).toBe(false)
    expect(selectionCoversBatch('WS-1111-2222-3333-4444\nWS-5555-6666-7777-8888', multiBatch)).toBe(false)
    expect(selectionCoversBatch('anything', '')).toBe(false)
  })
})

describe('SessionExpiryCoordinator handoff with in-flight code generation', () => {
  it('defers passive timer expiry while code generation is in flight and preserves newly delivered unsaved codes', () => {
    vi.useFakeTimers()
    try {
      const h = createHarness()
      let activeSession = true
      let generating = true
      const clearCredentials = vi.fn()
      const expireSession = vi.fn(() => {
        activeSession = false
        h.delivered.onSessionExpired()
      })

      const coordinator = new SessionExpiryCoordinator({
        isActiveSession: () => activeSession,
        isGeneratingCodes: () => generating,
        clearCredentials,
        expireSession,
      })

      coordinator.track(5)
      vi.advanceTimersByTime(5_000)

      // Timer clears credentials immediately but waits for POST /codes to finish before tearing down.
      expect(clearCredentials).toHaveBeenCalledTimes(1)
      expect(expireSession).not.toHaveBeenCalled()

      // Committed 201 delivers plaintext codes right before generation settles.
      h.delivered.present(makeCreatedCodes())
      generating = false
      coordinator.onGenerationSettled()

      expect(expireSession).toHaveBeenCalledTimes(1)
      expect(h.delivered.hasUnsaved()).toBe(true)
      expect(h.delivered.isPreserved()).toBe(true)
      expect(h.delivered.preservedView()).toBe(h.createdViews[0])
    } finally {
      vi.useRealTimers()
    }
  })

  it('cancels deferred expiry on manual sign-out and ignores expiry callbacks once signed out', () => {
    vi.useFakeTimers()
    try {
      let activeSession = true
      let generating = true
      const clearCredentials = vi.fn()
      const expireSession = vi.fn(() => {
        activeSession = false
      })

      const coordinator = new SessionExpiryCoordinator({
        isActiveSession: () => activeSession,
        isGeneratingCodes: () => generating,
        clearCredentials,
        expireSession,
      })

      coordinator.track(10)
      coordinator.notifyExpired()
      expect(clearCredentials).toHaveBeenCalledTimes(1)
      expect(expireSession).not.toHaveBeenCalled()

      // User confirms manual sign-out while POST /codes was still in flight.
      coordinator.cancel()
      activeSession = false
      generating = false
      coordinator.onGenerationSettled()
      vi.advanceTimersByTime(10_000)

      expect(expireSession).not.toHaveBeenCalled()

      // Late 401 after signing out is ignored.
      coordinator.notifyExpired()
      expect(expireSession).not.toHaveBeenCalled()
    } finally {
      vi.useRealTimers()
    }
  })

  it('chains timeouts cleanly when TTL exceeds 32-bit timer limit', () => {
    vi.useFakeTimers()
    try {
      const expireSession = vi.fn()
      const coordinator = new SessionExpiryCoordinator({
        isActiveSession: () => true,
        isGeneratingCodes: () => false,
        clearCredentials: vi.fn(),
        expireSession,
      })

      const over32BitSeconds = 2_200_000
      coordinator.track(over32BitSeconds)
      vi.advanceTimersByTime(2_147_483_647)
      expect(expireSession).not.toHaveBeenCalled()

      vi.advanceTimersByTime(over32BitSeconds * 1000 - 2_147_483_647)
      expect(expireSession).toHaveBeenCalledTimes(1)
    } finally {
      vi.useRealTimers()
    }
  })
})
