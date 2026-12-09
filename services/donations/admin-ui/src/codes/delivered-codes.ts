import type { CreatedCodes } from '../../../src/model'
import type { Locale } from '../locales'
import { codeCopy, type CodeCopy } from './copy'

export type PreservedCodesStatus = 'none' | 'unsaved' | 'saved'

export interface BeforeUnloadGuardEvent {
  preventDefault(): void
}

export interface DeliveredCodesHost {
  confirm(message: string): boolean
  addBeforeUnload(listener: (event: BeforeUnloadGuardEvent) => void): void
  removeBeforeUnload(listener: (event: BeforeUnloadGuardEvent) => void): void
}

export interface DeliveredCodesCallbacks {
  readonly onSaved: () => void
  readonly onDone: () => void
}

export interface DeliveredCodesViewPort {
  localize(next: CodeCopy): void
  setPreservedStatus(status: PreservedCodesStatus): void
}

export type DeliveredCodesViewFactory<TView extends DeliveredCodesViewPort> = (
  result: CreatedCodes,
  copy: CodeCopy,
  callbacks: DeliveredCodesCallbacks,
) => TView

export interface DeliveredCodesOptions<TView extends DeliveredCodesViewPort> {
  readonly locale: Locale
  readonly onChange: () => void
  readonly host: DeliveredCodesHost
  readonly createView: DeliveredCodesViewFactory<TView>
}

interface ActiveDelivery<TView> {
  readonly view: TView
  saved: boolean
  preserved: boolean
}

function preservedStatus(entry: ActiveDelivery<unknown>): PreservedCodesStatus {
  if (!entry.preserved) return 'none'
  return entry.saved ? 'saved' : 'unsaved'
}

export function formatDeliveredCodes(codes: readonly string[]): string {
  return codes.join('\n')
}

// Normalize CRLF/CR from platform selection serialization so manual whole-batch copies match
// identically across operating systems while rejecting partial or empty selections.
export function selectionCoversBatch(
  selectionText: string | null | undefined,
  batchText: string,
): boolean {
  if (!selectionText || batchText.length === 0) return false
  return selectionText.replaceAll('\r\n', '\n').replaceAll('\r', '\n').includes(batchText)
}

/**
 * Owns already-delivered one-time plaintext codes independently of the authenticated
 * server session so passive expiry can clear server-backed views immediately without
 * destroying unsaved codes that cannot be retrieved again.
 */
export class DeliveredCodes<TView extends DeliveredCodesViewPort> {
  private readonly host: DeliveredCodesHost
  private readonly createView: DeliveredCodesViewFactory<TView>
  private readonly onChange: () => void
  private locale: Locale
  private active: ActiveDelivery<TView> | null = null
  private beforeUnloadAttached = false

  private readonly handleBeforeUnload = (event: BeforeUnloadGuardEvent): void => {
    if (!this.hasUnsaved()) return
    event.preventDefault()
  }

  constructor(options: DeliveredCodesOptions<TView>) {
    this.locale = options.locale
    this.onChange = options.onChange
    this.host = options.host
    this.createView = options.createView
  }

  hasActive(): boolean {
    return this.active !== null
  }

  hasUnsaved(): boolean {
    return this.active !== null && !this.active.saved
  }

  isPreserved(): boolean {
    return this.active !== null && this.active.preserved
  }

  workspaceView(): TView | null {
    return this.active !== null && !this.active.preserved ? this.active.view : null
  }

  preservedView(): TView | null {
    return this.active !== null && this.active.preserved ? this.active.view : null
  }

  present(result: CreatedCodes): void {
    if (this.active !== null) return
    const entry: ActiveDelivery<TView> = {
      view: this.createView(result, codeCopy(this.locale), {
        onSaved: () => this.markSaved(entry),
        onDone: () => this.requestDismiss(entry),
      }),
      saved: false,
      preserved: false,
    }
    this.active = entry
    this.syncBeforeUnload()
    this.onChange()
  }

  setLocale(locale: Locale): void {
    if (locale === this.locale) return
    this.locale = locale
    this.active?.view.localize(codeCopy(locale))
  }

  // Passive expiry (12h timer or 401): clear already-saved codes so unattended screens
  // wipe cleanly, while preserving unsaved one-time plaintext for local save/dismissal.
  onSessionExpired(): void {
    if (this.active === null || this.active.preserved) return
    if (this.active.saved) {
      this.clearActive()
      return
    }
    this.active.preserved = true
    this.active.view.setPreservedStatus(preservedStatus(this.active))
    this.onChange()
  }

  // After re-authenticating: drop codes already saved on the login screen; return still-unsaved
  // codes to the authenticated Codes workspace without interrupting the operator.
  onSignedIn(): void {
    if (this.active === null || !this.active.preserved) return
    if (this.active.saved) {
      this.clearActive()
      return
    }
    this.active.preserved = false
    this.active.view.setPreservedStatus(preservedStatus(this.active))
    this.onChange()
  }

  // Unconditional cleanup after confirmed manual sign-out or initial unauthenticated boot.
  discard(): void {
    if (this.active === null) return
    this.clearActive()
  }

  private markSaved(entry: ActiveDelivery<TView>): void {
    if (this.active !== entry || entry.saved) return
    entry.saved = true
    if (entry.preserved) {
      entry.view.setPreservedStatus(preservedStatus(entry))
    }
    this.syncBeforeUnload()
  }

  private requestDismiss(entry: ActiveDelivery<TView>): void {
    if (this.active !== entry) return
    if (!entry.saved && !this.host.confirm(codeCopy(this.locale).confirmDiscard)) {
      return
    }
    this.clearActive()
  }

  private clearActive(): void {
    this.active = null
    this.syncBeforeUnload()
    this.onChange()
  }

  // Only block tab close/refresh while one-time plaintext codes have not been saved yet,
  // so operators who copied or downloaded can close the tab without a spurious prompt.
  private syncBeforeUnload(): void {
    const shouldAttach = this.hasUnsaved()
    if (shouldAttach === this.beforeUnloadAttached) return
    if (shouldAttach) {
      this.host.addBeforeUnload(this.handleBeforeUnload)
    } else {
      this.host.removeBeforeUnload(this.handleBeforeUnload)
    }
    this.beforeUnloadAttached = shouldAttach
  }
}
