import { describe, expect, it, vi } from 'vitest'
import type { ApiFailure, ApiResult } from '../admin-ui/src/api'
import type { CodeApi } from '../admin-ui/src/codes/api'
import {
  CodesController,
  type RevokeDialogHandle,
  type RevokeDialogLaunch,
} from '../admin-ui/src/codes/controller'
import {
  DeliveredCodes,
  type DeliveredCodesViewPort,
} from '../admin-ui/src/codes/delivered-codes'
import type {
  BatchInput,
  CodeBatch,
  CodePage,
  CodePreview,
  CreatedCodes,
  RevokeTarget,
} from '../src/model'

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

function makeBatch(id: string, overrides: Partial<CodeBatch> = {}): CodeBatch {
  return {
    id,
    plan: 'month',
    code_count: 2,
    max_uses: 1,
    total_used_count: 0,
    expires_at: null,
    revoked: false,
    note: `Batch ${id}`,
    created_at: 1_800_000_000,
    ...overrides,
  }
}

function makeCode(id: string, seq: number, overrides: Partial<CodePreview> = {}): CodePreview {
  return {
    id,
    seq,
    preview: `WS-000${seq}-****-****-****`,
    used_count: 0,
    last_redeemed_at: null,
    revoked: false,
    ...overrides,
  }
}

function makeCreatedCodes(batch: CodeBatch): CreatedCodes {
  return {
    batch,
    codes: ['WS-0123-4567-89AB-CDEF', 'WS-1234-5678-9ABC-DEF0'].slice(0, batch.code_count),
  }
}

function serverFailure(status = 500, error = 'service_unavailable'): ApiFailure {
  return { ok: false, status, error, retryAfterSeconds: null }
}

interface RecordedDialog {
  readonly launch: RevokeDialogLaunch
  readonly handle: RevokeDialogHandle
  closed: boolean
}

function createHarness(apiOverrides: Partial<CodeApi> = {}) {
  const delivered = new DeliveredCodes<DeliveredCodesViewPort>({
    locale: 'en',
    onChange: vi.fn(),
    host: {
      confirm: () => true,
      addBeforeUnload: vi.fn(),
      removeBeforeUnload: vi.fn(),
    },
    createView: () => ({
      localize: vi.fn(),
      setPreservedStatus: vi.fn(),
    }),
  })

  const batchesFn = vi.fn<CodeApi['batches']>(async () => ({
    ok: true,
    status: 200,
    data: { items: [], nextCursor: null },
  }))
  const codesFn = vi.fn<CodeApi['codes']>(async () => ({
    ok: true,
    status: 200,
    data: { items: [], nextCursor: null },
  }))
  const generateFn = vi.fn<CodeApi['generate']>(async () => serverFailure())
  const revokeFn = vi.fn<CodeApi['revoke']>(async () => ({
    ok: true,
    status: 200,
    data: { ok: true },
  }))

  const api: CodeApi = {
    batches: apiOverrides.batches ?? batchesFn,
    codes: apiOverrides.codes ?? codesFn,
    generate: apiOverrides.generate ?? generateFn,
    revoke: apiOverrides.revoke ?? revokeFn,
  }

  const dialogs: RecordedDialog[] = []
  const onStateChange = vi.fn()
  const onChromeChange = vi.fn()
  const onBatchCreated = vi.fn()
  const onGenerateSettled = vi.fn()

  const controller = new CodesController({
    api,
    locale: 'en',
    delivered,
    openRevokeDialog: launch => {
      const record: RecordedDialog = {
        launch,
        closed: false,
        handle: {
          close: () => {
            record.closed = true
          },
        },
      }
      dialogs.push(record)
      return record.handle
    },
    onStateChange,
    onChromeChange,
    onBatchCreated,
    onGenerateSettled,
  })

  return {
    controller,
    delivered,
    dialogs,
    batchesFn,
    codesFn,
    generateFn,
    revokeFn,
    onStateChange,
    onChromeChange,
    onBatchCreated,
    onGenerateSettled,
  }
}

const SAMPLE_INPUT: BatchInput = {
  plan: 'month',
  count: 1,
  max_uses: 1,
  expires_at: null,
  note: 'Test',
}

describe('CodesController revoke lifecycle and exclusive operation gating', () => {
  it('closes the revoke modal on onLeave and returns busy instead of false success during a refresh race', async () => {
    const batch = makeBatch('batch-new', { code_count: 1 })
    const initialLoad = createDeferred<ApiResult<CodePage<CodeBatch>> | null>()
    const retryLoad = createDeferred<ApiResult<CodePage<CodeBatch>> | null>()
    let loadCalls = 0

    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(() => {
        loadCalls += 1
        return loadCalls === 1 ? initialLoad.promise : retryLoad.promise
      }),
      generate: vi.fn<CodeApi['generate']>(async () => ({
        ok: true,
        status: 201,
        data: makeCreatedCodes(batch),
      })),
    })

    // 1. Initial tab entry fails, keeping loadState === 'failed'.
    h.controller.onEnter()
    initialLoad.resolve(serverFailure())
    await vi.waitFor(() => expect(h.controller.loadState).toBe('failed'))

    // 2. Generating a batch prepends it locally while loadState intentionally remains 'failed'.
    h.controller.generate(SAMPLE_INPUT)
    await vi.waitFor(() => expect(h.controller.batches.items).toHaveLength(1))
    expect(h.controller.loadState).toBe('failed')

    // 3. Open revoke modal, then leave and re-enter the tab so onEnter starts an in-flight refresh.
    h.controller.openRevoke({ kind: 'batch', batch: h.controller.batches.items[0]! })
    expect(h.dialogs).toHaveLength(1)
    expect(h.dialogs[0]!.closed).toBe(false)

    h.controller.onLeave()
    expect(h.dialogs[0]!.closed).toBe(true)

    h.controller.onEnter()
    expect(h.controller.busy).toBe(true)
    expect(h.controller.refreshing).toBe(true)

    // 4. Even if the stale confirm callback runs while busy, it must report busy (never revoked).
    const outcome = await h.dialogs[0]!.launch.onConfirm()
    expect(outcome).toEqual({ kind: 'busy' })
    expect(h.revokeFn).not.toHaveBeenCalled()
    expect(h.controller.batches.items[0]!.revoked).toBe(false)

    retryLoad.resolve({ ok: true, status: 200, data: { items: [batch], nextCursor: null } })
    await vi.waitFor(() => expect(h.controller.busy).toBe(false))
  })

  it('returns busy if another exclusive run is active when confirming, then succeeds once idle', async () => {
    const batch = makeBatch('batch-1')
    const refreshDeferred = createDeferred<ApiResult<CodePage<CodeBatch>> | null>()
    let loadCalls = 0
    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(async () => {
        loadCalls += 1
        if (loadCalls === 1) {
          return { ok: true, status: 200, data: { items: [batch], nextCursor: null } }
        }
        return refreshDeferred.promise
      }),
    })

    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('loaded'))

    h.controller.openRevoke({ kind: 'batch', batch: h.controller.batches.items[0]! })
    h.controller.refresh()
    expect(h.controller.busy).toBe(true)

    const blockedOutcome = await h.dialogs[0]!.launch.onConfirm()
    expect(blockedOutcome).toEqual({ kind: 'busy' })
    expect(h.revokeFn).not.toHaveBeenCalled()
    expect(h.controller.batches.items[0]!.revoked).toBe(false)

    refreshDeferred.resolve({ ok: true, status: 200, data: { items: [batch], nextCursor: null } })
    await vi.waitFor(() => expect(h.controller.busy).toBe(false))

    const retryOutcome = await h.dialogs[0]!.launch.onConfirm()
    expect(retryOutcome).toEqual({ kind: 'revoked' })
    expect(h.revokeFn).toHaveBeenCalledTimes(1)
    expect(h.controller.batches.items[0]!.revoked).toBe(true)
  })

  it('surfaces inline failure without duplicating actionError while modal stays open, and revokes individual codes', async () => {
    const batch = makeBatch('batch-2')
    const code1 = makeCode('code-1', 1)
    const code2 = makeCode('code-2', 2)
    const revokedTargets: RevokeTarget[] = []
    let failNext = true

    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(async () => ({
        ok: true,
        status: 200,
        data: { items: [batch], nextCursor: null },
      })),
      codes: vi.fn<CodeApi['codes']>(async () => ({
        ok: true,
        status: 200,
        data: { items: [code1, code2], nextCursor: null },
      })),
      revoke: vi.fn<CodeApi['revoke']>(async target => {
        revokedTargets.push(target)
        if (failNext) {
          failNext = false
          return serverFailure(503)
        }
        return { ok: true, status: 200, data: { ok: true } }
      }),
    })

    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('loaded'))

    h.controller.toggleDetails(batch.id)
    await vi.waitFor(() => expect(h.controller.details?.batchId).toBe(batch.id))

    const targetCode = h.controller.details!.page.items[0]!
    h.controller.openRevoke({ kind: 'code', batch: h.controller.batches.items[0]!, code: targetCode })

    const failed = await h.dialogs[0]!.launch.onConfirm()
    expect(failed.kind).toBe('failed')
    expect(h.controller.actionError).toBeNull()
    expect(h.controller.details!.page.items[0]!.revoked).toBe(false)

    const succeeded = await h.dialogs[0]!.launch.onConfirm()
    expect(succeeded).toEqual({ kind: 'revoked' })
    expect(revokedTargets).toEqual([{ code_id: 'code-1' }, { code_id: 'code-1' }])
    expect(h.controller.details!.page.items[0]!.revoked).toBe(true)
    expect(h.controller.details!.page.items[1]!.revoked).toBe(false)
    expect(h.controller.actionError).toBeNull()
  })

  it('keeps an in-flight revoke running across onLeave and surfaces its failure in actionError across automatic onEnter recovery', async () => {
    const batch = makeBatch('batch-3', { code_count: 1 })
    const revokeDeferred = createDeferred<ApiResult<{ ok: true }> | null>()
    let revokeSignal: AbortSignal | undefined
    let loadCalls = 0

    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(async () => {
        loadCalls += 1
        if (loadCalls === 1) return serverFailure()
        return { ok: true, status: 200, data: { items: [batch], nextCursor: null } }
      }),
      generate: vi.fn<CodeApi['generate']>(async () => ({
        ok: true,
        status: 201,
        data: makeCreatedCodes(batch),
      })),
      revoke: vi.fn<CodeApi['revoke']>((_target, signal) => {
        revokeSignal = signal
        return revokeDeferred.promise
      }),
    })

    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('failed'))

    h.controller.generate(SAMPLE_INPUT)
    await vi.waitFor(() => expect(h.controller.batches.items).toHaveLength(1))

    h.controller.openRevoke({ kind: 'batch', batch: h.controller.batches.items[0]! })
    const confirmPromise = h.dialogs[0]!.launch.onConfirm()

    // Leaving closes the modal immediately without aborting the in-flight mutation.
    h.controller.onLeave()
    expect(h.dialogs[0]!.closed).toBe(true)
    expect(revokeSignal?.aborted).toBe(false)

    // When the detached revoke fails, the failure falls back to actionError instead of being lost.
    const failure = serverFailure(500)
    revokeDeferred.resolve(failure)
    const outcome = await confirmPromise
    expect(outcome.kind).toBe('failed')
    expect(h.controller.actionError).toEqual({ failure, checkBatches: false })
    expect(h.controller.batches.items[0]!.revoked).toBe(false)

    // Re-entering retries the failed list load while preserving the unread revoke actionError.
    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('loaded'))
    expect(h.controller.actionError).toEqual({ failure, checkBatches: false })

    // Explicit user refresh clears stale action errors.
    h.controller.refresh()
    await vi.waitFor(() => expect(h.controller.busy).toBe(false))
    expect(h.controller.actionError).toBeNull()
  })

  it('commits an in-flight revoke that succeeds after onLeave while preserving cached details', async () => {
    const batch = makeBatch('batch-4')
    const code = makeCode('code-4', 1)
    const revokeDeferred = createDeferred<ApiResult<{ ok: true }> | null>()

    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(async () => ({
        ok: true,
        status: 200,
        data: { items: [batch], nextCursor: null },
      })),
      codes: vi.fn<CodeApi['codes']>(async () => ({
        ok: true,
        status: 200,
        data: { items: [code], nextCursor: null },
      })),
      revoke: vi.fn<CodeApi['revoke']>(() => revokeDeferred.promise),
    })

    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('loaded'))

    h.controller.toggleDetails(batch.id)
    await vi.waitFor(() => expect(h.controller.details?.batchId).toBe(batch.id))

    h.controller.openRevoke({ kind: 'batch', batch: h.controller.batches.items[0]! })
    const confirmPromise = h.dialogs[0]!.launch.onConfirm()

    h.controller.onLeave()
    expect(h.dialogs[0]!.closed).toBe(true)
    expect(h.controller.batches.items).toHaveLength(1)
    expect(h.controller.details?.batchId).toBe(batch.id)

    revokeDeferred.resolve({ ok: true, status: 200, data: { ok: true } })
    expect(await confirmPromise).toEqual({ kind: 'revoked' })
    expect(h.controller.batches.items[0]!.revoked).toBe(true)
    expect(h.controller.actionError).toBeNull()
  })

  it('aborts in-flight and late revokes on dispose without recording actionError', async () => {
    const batch = makeBatch('batch-5')
    const revokeDeferred = createDeferred<ApiResult<{ ok: true }> | null>()
    let revokeSignal: AbortSignal | undefined

    const h = createHarness({
      batches: vi.fn<CodeApi['batches']>(async () => ({
        ok: true,
        status: 200,
        data: { items: [batch], nextCursor: null },
      })),
      revoke: vi.fn<CodeApi['revoke']>((_target, signal) => {
        revokeSignal = signal
        return revokeDeferred.promise
      }),
    })

    h.controller.onEnter()
    await vi.waitFor(() => expect(h.controller.loadState).toBe('loaded'))

    h.controller.openRevoke({ kind: 'batch', batch: h.controller.batches.items[0]! })
    const confirmPromise = h.dialogs[0]!.launch.onConfirm()

    h.controller.dispose()
    expect(h.dialogs[0]!.closed).toBe(true)
    expect(revokeSignal?.aborted).toBe(true)

    revokeDeferred.resolve(null)
    expect(await confirmPromise).toEqual({ kind: 'aborted' })
    expect(h.controller.actionError).toBeNull()

    // Any late callback after dispose also reports aborted.
    expect(await h.dialogs[0]!.launch.onConfirm()).toEqual({ kind: 'aborted' })
  })
})
