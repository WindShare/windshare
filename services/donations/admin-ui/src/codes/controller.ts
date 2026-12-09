import type {
  BatchInput,
  CodeBatch,
  CodePage,
  CodePreview,
  CreatedCodes,
  RevokeTarget,
} from '../../../src/model'
import { formatApiError, type ApiFailure, type ApiResult } from '../api'
import { getCopy, type Locale } from '../locales'
import type { CodeApi } from './api'
import { codeCopy } from './copy'
import type { DeliveredCodes, DeliveredCodesViewPort } from './delivered-codes'

const HTTP_SERVER_ERROR_MIN = 500
const QUIET_REFRESH_TIMEOUT_MS = 4000

export type BatchLoadState = 'idle' | 'loading' | 'loaded' | 'failed'

export interface BatchDetails {
  readonly batchId: string
  readonly page: CodePage<CodePreview>
}

export type RevokeRequest =
  | { readonly kind: 'batch'; readonly batch: CodeBatch }
  | { readonly kind: 'code'; readonly batch: CodeBatch; readonly code: CodePreview }

export type RevokeOutcome =
  | { readonly kind: 'revoked' }
  | { readonly kind: 'failed'; readonly message: string }
  | { readonly kind: 'busy' }
  | { readonly kind: 'aborted' }

export interface RevokeDialogHandle {
  close(): void
}

export interface RevokeDialogLaunch {
  readonly request: RevokeRequest
  readonly onConfirm: () => Promise<RevokeOutcome>
  readonly onClose: () => void
}

export interface WorkspaceError {
  readonly failure: ApiFailure
  readonly checkBatches: boolean
}

export type ExclusiveRunResult<T> =
  | { readonly ran: true; readonly value: T }
  | { readonly ran: false; readonly reason: 'busy' | 'aborted' }

export interface CodesTimerPort {
  setTimeout(callback: () => void, delayMs: number): number
  clearTimeout(handle: number): void
}

export interface CodesControllerOptions<TView extends DeliveredCodesViewPort> {
  readonly api: CodeApi
  readonly locale: Locale
  readonly delivered: DeliveredCodes<TView>
  readonly openRevokeDialog: (launch: RevokeDialogLaunch) => RevokeDialogHandle
  readonly onStateChange: () => void
  readonly onChromeChange: () => void
  readonly onBatchCreated: () => void
  readonly onGenerateSettled: () => void
  readonly timer?: CodesTimerPort
}

interface RunOptions {
  readonly isRefresh?: boolean
  readonly preserveActionError?: boolean
}

const defaultTimer: CodesTimerPort = {
  setTimeout: (callback, delayMs) => Number(globalThis.setTimeout(callback, delayMs)),
  clearTimeout: handle => globalThis.clearTimeout(handle),
}

function isUncertainMutationFailure(failure: ApiFailure): boolean {
  return failure.status === 0 || failure.status >= HTTP_SERVER_ERROR_MIN || failure.error === 'invalid_response'
}

/**
 * Owns SuperShare Codes workflow state, exclusive operation gating, and revoke dialog lifecycle
 * independently of DOM APIs so concurrency and tab-transition invariants stay unit-testable.
 */
export class CodesController<TView extends DeliveredCodesViewPort> {
  private readonly session = new AbortController()
  private readonly options: CodesControllerOptions<TView>
  private readonly timer: CodesTimerPort
  private activeDialog: RevokeDialogHandle | null = null
  private lastChromeBusy = false
  private lastChromeRefreshing = false

  locale: Locale
  batches: CodePage<CodeBatch> = { items: [], nextCursor: null }
  details: BatchDetails | null = null
  loadState: BatchLoadState = 'idle'
  loadError: ApiFailure | null = null
  actionError: WorkspaceError | null = null
  busy = false
  refreshing = false
  generating = false

  constructor(options: CodesControllerOptions<TView>) {
    this.options = options
    this.locale = options.locale
    this.timer = options.timer ?? defaultTimer
  }

  setLocale(locale: Locale): void {
    if (locale === this.locale) return
    this.locale = locale
    this.emitStateChange()
  }

  onEnter(): void {
    if (this.loadState === 'idle' || this.loadState === 'failed') {
      // Preserve an unread actionError (e.g. a revoke that failed after leaving the tab) when
      // re-entering triggers automatic list recovery.
      void this.run(() => this.load(null), { isRefresh: true, preserveActionError: true })
    }
  }

  // Close tab-scoped confirmation modals when switching tabs without aborting in-flight mutations
  // or clearing cached batch/detail state.
  onLeave(): void {
    this.closeActiveDialog()
  }

  // Abort in-flight requests and block new mutations without detaching UI state so manual
  // sign-out can freeze the workspace before awaiting POST /logout.
  cancelSession(): void {
    this.session.abort()
    this.closeActiveDialog()
    this.busy = false
    this.refreshing = false
    this.generating = false
  }

  dispose(): void {
    this.cancelSession()
  }

  refresh(): void {
    void this.run(() => this.load(null), { isRefresh: true })
  }

  toggleDetails(id: string): void {
    if (this.details?.batchId === id) {
      this.details = null
      this.emitStateChange()
      return
    }
    this.loadDetails(id, null)
  }

  loadMoreBatches(): void {
    void this.run(() => this.load(this.batches.nextCursor))
  }

  loadMoreCodes(): void {
    if (this.details) this.loadDetails(this.details.batchId, this.details.page.nextCursor)
  }

  dismissActionError(): void {
    if (this.actionError === null) return
    this.actionError = null
    this.emitStateChange()
  }

  generate(input: BatchInput): void {
    if (this.options.delivered.hasActive()) return
    void this.run(async () => {
      const res = await this.requestGenerate(input)
      if (this.session.signal.aborted || !res || res.ok) return
      const uncertain = isUncertainMutationFailure(res)
      this.actionError = { failure: res, checkBatches: uncertain }
      if (uncertain) {
        this.emitStateChange()
        await this.refreshBatchesQuietly()
      }
    })
  }

  openRevoke(request: RevokeRequest): void {
    if (this.busy || this.session.signal.aborted) return
    this.closeActiveDialog()
    let handle: RevokeDialogHandle | null = null
    handle = this.options.openRevokeDialog({
      request,
      onConfirm: () => this.performRevoke(request, () => handle !== null && this.activeDialog === handle),
      onClose: () => {
        if (handle !== null && this.activeDialog === handle) {
          this.activeDialog = null
        }
      },
    })
    this.activeDialog = handle
  }

  formatFailure(failure: ApiFailure): string {
    const t = codeCopy(this.locale)
    return failure.error === 'invalid_batch'
      ? t.invalidBatch
      : formatApiError(failure, getCopy(this.locale))
  }

  formatActionError(entry: WorkspaceError): string {
    const t = codeCopy(this.locale)
    const base = this.formatFailure(entry.failure)
    if (!entry.checkBatches) return base
    return `${base}${this.locale === 'en' ? ' ' : ''}${t.checkBatchesBeforeRetry}`
  }

  private closeActiveDialog(): void {
    const dialog = this.activeDialog
    if (dialog === null) return
    this.activeDialog = null
    dialog.close()
  }

  // A response arriving after logout must never repopulate a future session's plaintext panel.
  private readAction<T>(res: ApiResult<T> | null): T | null {
    if (this.session.signal.aborted || !res) return null
    if (res.ok) return res.data
    this.actionError = { failure: res, checkBatches: false }
    return null
  }

  private async run<T>(work: () => Promise<T>, options: RunOptions = {}): Promise<ExclusiveRunResult<T>> {
    if (this.session.signal.aborted) return { ran: false, reason: 'aborted' }
    if (this.busy) return { ran: false, reason: 'busy' }
    const isRefresh = options.isRefresh === true
    this.busy = true
    this.refreshing = isRefresh
    if (!options.preserveActionError) {
      this.actionError = null
    }
    if (isRefresh) {
      this.loadError = null
      if (this.loadState !== 'loaded') this.loadState = 'loading'
    } else if (this.loadState === 'loaded') {
      this.loadError = null
    }
    this.emitStateChange()
    try {
      return { ran: true, value: await work() }
    } finally {
      this.busy = false
      this.refreshing = false
      if (!this.session.signal.aborted) this.emitStateChange()
    }
  }

  private async load(after: string | null): Promise<void> {
    const res = await this.options.api.batches(after, this.session.signal)
    if (this.session.signal.aborted || !res) return
    if (!res.ok) {
      if (after === null) {
        this.loadError = res
        if (this.loadState !== 'loaded') this.loadState = 'failed'
      } else {
        this.actionError = { failure: res, checkBatches: false }
      }
      return
    }
    if (after !== null) res.data.items.unshift(...this.batches.items)
    else this.details = null
    this.batches = res.data
    this.loadState = 'loaded'
    this.loadError = null
  }

  // After an uncertain generate failure (dropped response / 5xx / truncated JSON), try a bounded
  // refresh without overwriting the primary error so the admin can spot an already-committed batch.
  private async refreshBatchesQuietly(): Promise<void> {
    const controller = new AbortController()
    const abort = (): void => controller.abort()
    this.session.signal.addEventListener('abort', abort, { once: true })
    const timer = this.timer.setTimeout(abort, QUIET_REFRESH_TIMEOUT_MS)
    try {
      const res = await this.options.api.batches(null, controller.signal)
      if (this.session.signal.aborted || !res || !res.ok) return
      this.details = null
      this.batches = res.data
      this.loadState = 'loaded'
      this.loadError = null
    } finally {
      this.timer.clearTimeout(timer)
      this.session.signal.removeEventListener('abort', abort)
    }
  }

  private loadDetails(id: string, after: string | null): void {
    void this.run(async () => {
      const page = this.readAction(await this.options.api.codes(id, after, this.session.signal))
      if (!page) return
      if (after !== null && this.details?.batchId === id) page.items.unshift(...this.details.page.items)
      this.details = { batchId: id, page }
    })
  }

  private async requestGenerate(input: BatchInput): Promise<ApiResult<CreatedCodes> | null> {
    this.generating = true
    try {
      const res = await this.options.api.generate(input, this.session.signal)
      if (!this.session.signal.aborted && res?.ok) {
        this.options.onBatchCreated()
        this.options.delivered.present(res.data)
        // Prepend the committed batch from the 201 response directly instead of issuing a
        // follow-up GET /batches, avoiding unnecessary round-trips and resets of expanded/paged state.
        this.batches = {
          items: [res.data.batch, ...this.batches.items],
          nextCursor: this.batches.nextCursor,
        }
      }
      return res
    } finally {
      this.generating = false
      this.options.onGenerateSettled()
    }
  }

  private async performRevoke(
    request: RevokeRequest,
    isDialogAttached: () => boolean,
  ): Promise<RevokeOutcome> {
    const target: RevokeTarget =
      request.kind === 'batch' ? { batch_id: request.batch.id } : { code_id: request.code.id }
    const result = await this.run<RevokeOutcome>(async () => {
      const res = await this.options.api.revoke(target, this.session.signal)
      if (this.session.signal.aborted || !res) return { kind: 'aborted' }
      if (!res.ok) {
        // When onLeave() closed the modal while this request was already in flight, surface the
        // failure in the workspace banner so leaving the tab never swallows a revoke error.
        if (!isDialogAttached()) {
          this.actionError = { failure: res, checkBatches: false }
        }
        return { kind: 'failed', message: this.formatFailure(res) }
      }
      this.markRevoked(request)
      return { kind: 'revoked' }
    })
    if (!result.ran) {
      return result.reason === 'aborted' ? { kind: 'aborted' } : { kind: 'busy' }
    }
    return result.value
  }

  private markRevoked(request: RevokeRequest): void {
    if (request.kind === 'batch') {
      const batch = this.batches.items.find(b => b.id === request.batch.id)
      if (batch) batch.revoked = true
      return
    }
    const code = this.details?.page.items.find(c => c.id === request.code.id)
    if (code) code.revoked = true
  }

  private emitStateChange(): void {
    this.options.onStateChange()
    this.notifyChromeIfChanged()
  }

  private notifyChromeIfChanged(): void {
    if (this.busy === this.lastChromeBusy && this.refreshing === this.lastChromeRefreshing) return
    this.lastChromeBusy = this.busy
    this.lastChromeRefreshing = this.refreshing
    this.options.onChromeChange()
  }
}
