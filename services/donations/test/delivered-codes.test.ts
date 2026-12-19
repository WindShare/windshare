import { describe, expect, it, vi } from 'vitest'
import type { AdminApiClient, ApiResult } from '../admin-ui/src/api'
import type { CodeApi } from '../admin-ui/src/codes/api'
import { CodesController } from '../admin-ui/src/codes/controller'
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
import {
  performManualSignOut,
  type SignOutConfirmationReason,
} from '../admin-ui/src/sign-out'
import type { BatchInput, CodeBatch, CodePage, CreatedCodes } from '../src/model'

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

interface Deferred<T> {
  readonly promise: Promise<T>
  resolve(value: T): void
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(res => {
    resolve = res
  })
  return { promise, resolve }
}

const SAMPLE_BATCH_INPUT: BatchInput = {
  plan: 'month',
  count: 1,
  max_uses: 1,
  expires_at: null,
  note: 'Test batch',
}

function createSignOutHarness(apiOverrides: Partial<CodeApi> = {}) {
  const deliveredHarness = createHarness()
  let activeSession = true
  let signingOut = false
  const expireSession = vi.fn(() => {
    activeSession = false
    deliveredHarness.delivered.onSessionExpired()
  })
  const controller = new CodesController({
    api: {
      batches:
        apiOverrides.batches ??
        vi.fn<CodeApi['batches']>(async () => ({
          ok: true,
          status: 200,
          data: { items: [], nextCursor: null },
        })),
      codes:
        apiOverrides.codes ??
        vi.fn<CodeApi['codes']>(async () => ({
          ok: true,
          status: 200,
          data: { items: [], nextCursor: null },
        })),
      generate:
        apiOverrides.generate ??
        vi.fn<CodeApi['generate']>(async () => ({
          ok: true,
          status: 201,
          data: makeCreatedCodes(),
        })),
      revoke:
        apiOverrides.revoke ??
        vi.fn<CodeApi['revoke']>(async () => ({
          ok: true,
          status: 200,
          data: { ok: true },
        })),
    },
    locale: 'en',
    delivered: deliveredHarness.delivered,
    openRevokeDialog: () => ({ close: vi.fn() }),
    onStateChange: vi.fn(),
    onChromeChange: vi.fn(),
    onBatchCreated: vi.fn(),
    onGenerateSettled: () => coordinator.onGenerationSettled(),
  })
  const coordinator = new SessionExpiryCoordinator({
    isActiveSession: () => activeSession && !signingOut,
    isGeneratingCodes: () => controller.generating,
    clearCredentials: vi.fn(),
    expireSession,
  })
  const confirmReasons: SignOutConfirmationReason[] = []
  let nextConfirm = true
  let logoutImpl: () => Promise<void> = async () => {}
  const logout = vi.fn<AdminApiClient['logout']>(async () => {
    await logoutImpl()
    return { ok: true, status: 200, data: { ok: true } }
  })
  const signOutFailed = vi.fn(() => {
    signingOut = false
  })
  const finishSignOut = vi.fn(() => {
    activeSession = false
    signingOut = false
  })

  return {
    ...deliveredHarness,
    controller,
    coordinator,
    expireSession,
    confirmReasons,
    logout,
    signOutFailed,
    finishSignOut,
    isSigningOut: () => signingOut,
    setNextConfirm: (value: boolean) => {
      nextConfirm = value
    },
    setLogoutImpl: (impl: () => Promise<void>) => {
      logoutImpl = impl
    },
    signOut: () =>
      performManualSignOut({
        isSigningOut: () => signingOut,
        isGeneratingCodes: () => controller.generating,
        hasUnsavedCodes: () => deliveredHarness.delivered.hasUnsaved(),
        confirm: reason => {
          confirmReasons.push(reason)
          return nextConfirm
        },
        beginSignOut: () => {
          coordinator.cancel()
          controller.dispose()
          deliveredHarness.delivered.discard()
          signingOut = true
        },
        logout,
        signOutFailed,
        finishSignOut,
      }),
  }
}

describe('performManualSignOut coordination with in-flight code generation and DeliveredCodes', () => {
  it('requires a session refresh when the page no longer represents the current login', async () => {
    const h = createSignOutHarness()
    h.logout.mockResolvedValueOnce({ ok: false, status: 403, error: 'invalid_csrf_token', retryAfterSeconds: null })
    expect(await h.signOut()).toBe(false)
    expect(h.signOutFailed).toHaveBeenCalledWith({ recovery: 'refresh_session' })
    expect(h.finishSignOut).not.toHaveBeenCalled()
    expect(h.logout).toHaveBeenCalledTimes(1)
  })

  it('allows a retry after a lost reply and accepts confirmation that the session already ended', async () => {
    const h = createSignOutHarness()
    const lost = { ok: false, status: 0, error: 'network_error', retryAfterSeconds: null } as const
    h.logout.mockResolvedValueOnce(lost)
      .mockResolvedValueOnce({ ok: false, status: 401, error: 'unauthorized', retryAfterSeconds: null })
    expect(await h.signOut()).toBe(false)
    expect(h.signOutFailed).toHaveBeenCalledWith({ recovery: 'retry', cause: lost })
    expect(h.finishSignOut).not.toHaveBeenCalled()
    expect(await h.signOut()).toBe(true)
    expect(h.finishSignOut).toHaveBeenCalledTimes(1)
    expect(h.confirmReasons).toEqual([])
  })

  it('guards in-flight generation, switches to unsaved guard after delivery, and skips prompting once saved', async () => {
    const generateDeferred = createDeferred<ApiResult<CreatedCodes> | null>()
    let generateSignal: AbortSignal | undefined
    const h = createSignOutHarness({
      generate: vi.fn<CodeApi['generate']>((_input, signal) => {
        generateSignal = signal
        return generateDeferred.promise
      }),
    })

    h.controller.generate(SAMPLE_BATCH_INPUT)
    expect(h.controller.generating).toBe(true)

    // Declining confirmation during pending generation leaves the request and session untouched.
    h.setNextConfirm(false)
    expect(await h.signOut()).toBe(false)
    expect(h.confirmReasons).toEqual(['generating_codes'])
    expect(generateSignal?.aborted).toBe(false)
    expect(h.logout).not.toHaveBeenCalled()
    expect(h.isSigningOut()).toBe(false)

    // Once the 201 lands, sign-out switches to guarding the unsaved plaintext batch.
    generateDeferred.resolve({ ok: true, status: 201, data: makeCreatedCodes() })
    await vi.waitFor(() => expect(h.delivered.hasUnsaved()).toBe(true))
    expect(h.controller.generating).toBe(false)

    expect(await h.signOut()).toBe(false)
    expect(h.confirmReasons).toEqual(['generating_codes', 'unsaved_codes'])
    expect(h.logout).not.toHaveBeenCalled()

    // Saving the codes removes the guard so subsequent sign-out proceeds without prompting.
    h.createdViews[0]!.callbacks.onSaved()
    expect(h.delivered.hasUnsaved()).toBe(false)
    expect(await h.signOut()).toBe(true)
    expect(h.confirmReasons).toEqual(['generating_codes', 'unsaved_codes'])
    expect(h.logout).toHaveBeenCalledTimes(1)
    expect(h.finishSignOut).toHaveBeenCalledTimes(1)
    expect(h.delivered.hasActive()).toBe(false)
  })

  it('cancels generation before awaiting logout so a late 201 response or duplicate click cannot repopulate codes', async () => {
    const generateDeferred = createDeferred<ApiResult<CreatedCodes> | null>()
    const logoutDeferred = createDeferred<void>()
    let generateSignal: AbortSignal | undefined
    const generateFn = vi.fn<CodeApi['generate']>((_input, signal) => {
      generateSignal = signal
      return generateDeferred.promise
    })
    const h = createSignOutHarness({ generate: generateFn })
    h.setLogoutImpl(() => logoutDeferred.promise)

    h.controller.generate(SAMPLE_BATCH_INPUT)
    // Simulate passive expiry arriving while generation was already in flight.
    h.coordinator.notifyExpired()
    expect(h.expireSession).not.toHaveBeenCalled()

    h.setNextConfirm(true)
    const signOutPromise = h.signOut()

    // Confirmation synchronously aborts the codes session before /logout settles.
    expect(h.confirmReasons).toEqual(['generating_codes'])
    expect(generateSignal?.aborted).toBe(true)
    expect(h.isSigningOut()).toBe(true)
    expect(h.logout).toHaveBeenCalledTimes(1)

    // Duplicate sign-out clicks and late generate attempts during /logout are ignored.
    expect(await h.signOut()).toBe(false)
    h.controller.generate(SAMPLE_BATCH_INPUT)
    expect(generateFn).toHaveBeenCalledTimes(1)
    expect(h.logout).toHaveBeenCalledTimes(1)

    // Even if a buffered 201 payload resolves while /logout is pending, DeliveredCodes stays empty.
    generateDeferred.resolve({ ok: true, status: 201, data: makeCreatedCodes() })
    await Promise.resolve()
    await Promise.resolve()
    expect(h.delivered.hasActive()).toBe(false)
    expect(h.delivered.hasUnsaved()).toBe(false)
    expect(h.expireSession).not.toHaveBeenCalled()

    logoutDeferred.resolve()
    expect(await signOutPromise).toBe(true)
    expect(h.finishSignOut).toHaveBeenCalledTimes(1)
    expect(h.delivered.hasActive()).toBe(false)
  })

  it('does not prompt during non-generating read operations such as batch refreshes', async () => {
    const refreshDeferred = createDeferred<ApiResult<CodePage<CodeBatch>> | null>()
    let refreshSignal: AbortSignal | undefined
    const h = createSignOutHarness({
      batches: vi.fn<CodeApi['batches']>((_after, signal) => {
        refreshSignal = signal
        return refreshDeferred.promise
      }),
    })

    h.controller.onEnter()
    expect(h.controller.busy).toBe(true)
    expect(h.controller.refreshing).toBe(true)
    expect(h.controller.generating).toBe(false)

    expect(await h.signOut()).toBe(true)
    expect(h.confirmReasons).toEqual([])
    expect(refreshSignal?.aborted).toBe(true)
    expect(h.logout).toHaveBeenCalledTimes(1)
    expect(h.finishSignOut).toHaveBeenCalledTimes(1)
  })
})
