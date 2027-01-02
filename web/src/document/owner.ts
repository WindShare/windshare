import type { ComponentType } from 'react'
import type { CapabilityRecipient, PickupIntent, PickupTransition } from '../application/browser-share/pickup-handoff'
import type { PickupInterruption, PickupResult } from '../application/pickup/client'
import type {
  CapabilitySubmissionClassification,
  CapturedLocation,
} from '../ui/capability/location'
import { pickupPageUrl } from '../ui/capability/pickup-input'
import { classifyReceiveInput, pickupOutcome, receiveEntry, type ReceiveEntry, type ReceiveOutcome } from '../ui/capability/receive-entry'
import {
  classifyShareHandoffLocation,
  resolveBareKeyShareHandoff,
  type BareKeyHandoffUrlBuilder,
  type ExternalBrowserHandoff,
  type InAppBrowser,
  type ShareHandoffFailureReason,
  type ShareHandoffRejectionReason,
  type ShareHandoffResolutionKind,
} from './in-app-browser'

export type ShareRecoveryReason = 'missing-key' | 'cancelled' | 'enter-another'

export type ReceiverSurfaceState = 'active' | 'idle' | 'cancelled' | 'enter-another'

export interface DocumentRuntimeViewProps {
  readonly entry: ReceiveEntry
  readonly onEndAccess: (cleanup?: () => Promise<void>) => void
  readonly downloadsOpen: boolean
  readonly onDownloadsOpenChange: (open: boolean) => void
}

type PickupClient = typeof import('../application/pickup/client')
type PickupPreparation = PickupInterruption | { kind: 'ready', intent: PickupIntent, client: PickupClient }

export interface DocumentRuntime extends CapabilityRecipient {
  loadPickup(): Promise<PickupClient>
  readonly View: ComponentType<DocumentRuntimeViewProps>
  readonly Downloads: ComponentType<{
    readonly open: boolean
    readonly onOpenChange: (open: boolean) => void
    readonly entryLabel: string
    readonly entryDescription: string
  }>
  readonly surface: { subscribe(listener: () => void): () => void; getSnapshot(): ReceiverSurfaceState }
  /** Activates `surface` synchronously on an idle runtime so opening hands off directly to receiver. */
  openLocation(location: CapturedLocation): void
  refreshDownloads(): Promise<void>
  dispose(): Promise<void>
}

interface OpenIntent { readonly id: number; readonly location: CapturedLocation }
type RuntimeState =
  | { readonly kind: 'unloaded'; readonly recoveryReason: ShareRecoveryReason }
  | { readonly kind: 'handoff'; readonly handoff: ExternalBrowserHandoff }
  | {
      readonly kind: 'loading'
      readonly attempt: number
      readonly work: Promise<void>
      readonly intent: OpenIntent | null
      readonly recoveryReason: ShareRecoveryReason
    }
  | {
      readonly kind: 'ready'
      readonly runtime: DocumentRuntime
      readonly stop: () => void
      readonly fallbackReason: ShareRecoveryReason
    }
  | {
      readonly kind: 'failed'
      readonly attempt: number
      readonly intent: OpenIntent | null
      readonly recoveryReason: ShareRecoveryReason
    }
  | { readonly kind: 'disposed' }

export interface DocumentSnapshot {
  readonly view: ReceiveEntry | 'opening' | 'receiver' | 'open-in-browser'
  readonly recoveryReason: ShareRecoveryReason | null
  readonly loading: boolean
  readonly failed: boolean
  readonly downloadsOpen: boolean
  readonly runtime: DocumentRuntime | null
  readonly handoff: ExternalBrowserHandoff | null
}

export interface DocumentOwnerOptions {
  readonly pageUrl: string
  readonly inAppBrowser?: InAppBrowser | null
  readonly supportsPickup?: () => boolean
  readonly prepareHandoffUrl?: (url: string) => boolean
  readonly buildBareKeyHandoffUrl?: BareKeyHandoffUrlBuilder
  readonly load: () => Promise<() => DocumentRuntime>
  readonly acceptDiagnostics: (location: CapturedLocation) => void
  readonly record: (event: Readonly<{
    attempt: number
    intentId: number | null
    transition: 'handoff' | 'handoff-rejected' | 'handoff-failed' | 'loading' | 'ready' | 'failed' | 'disposed'
      | 'access-ended' | 'cleanup-complete' | 'cleanup-failed' | PickupTransition
    handoffResolution?: ShareHandoffResolutionKind
    handoffRejection?: ShareHandoffRejectionReason
    handoffFailure?: ShareHandoffFailureReason
    error?: unknown
  }>) => void
}

function sameHandoff(a: ExternalBrowserHandoff | null, b: ExternalBrowserHandoff | null): boolean {
  if (a === b) return true
  if (a === null || b === null) return false
  return a.kind === b.kind && a.url === b.url
    && a.canUseMenuHandoff === b.canUseMenuHandoff
    && a.browser.app === b.browser.app
    && a.browser.platform === b.browser.platform
}

function sameSnapshot(left: DocumentSnapshot, right: DocumentSnapshot): boolean {
  return left.view === right.view
    && left.recoveryReason === right.recoveryReason
    && left.loading === right.loading
    && left.failed === right.failed
    && left.downloadsOpen === right.downloadsOpen
    && left.runtime === right.runtime
    && sameHandoff(left.handoff, right.handoff)
}

/** One document owns loading and pending intent across React remounts and bfcache. */
export class DocumentOwner {
  readonly #options: DocumentOwnerOptions
  readonly entry: ReceiveEntry
  readonly #listeners = new Set<() => void>()
  #state: RuntimeState = { kind: 'unloaded', recoveryReason: 'missing-key' }
  #attempt = 0
  #intentId = 0
  #pendingHandoffId: number | null = null
  #pickup: AbortController | undefined
  #downloadsOpen = false
  #snapshot: DocumentSnapshot

  constructor(options: DocumentOwnerOptions) {
    this.#options = options
    this.entry = receiveEntry(options.pageUrl)
    const { view, recoveryReason } = this.#idleProjection('missing-key')
    this.#snapshot = Object.freeze({
      view,
      recoveryReason,
      loading: false,
      failed: false,
      downloadsOpen: false,
      runtime: null,
      handoff: null,
    })
  }
  readonly subscribe = (listener: () => void): (() => void) => {
    this.#listeners.add(listener)
    return () => { this.#listeners.delete(listener) }
  }
  readonly getSnapshot = (): DocumentSnapshot => this.#snapshot

  openLocation(location: CapturedLocation): void {
    if (this.#state.kind === 'disposed') return
    this.cancelSubmission()
    const inAppBrowser = this.#options.inAppBrowser ?? null
    if (inAppBrowser !== null) {
      if (this.entry === 'pickup') {
        this.#handoffPickup(inAppBrowser)
        return
      }
      this.#openInAppLocation(inAppBrowser, location)
      return
    }
    this.#openNormalLocation(location)
  }

  submitReceive(input: string): ReceiveOutcome | Promise<ReceiveOutcome> {
    if (this.#state.kind === 'disposed') return 'ignored'
    this.cancelSubmission()
    const trimmed = input.trim()
    if (trimmed.length === 0) return 'invalid'
    // Interactive form submissions share one strict Suite-02 syntax gate across normal and
    // in-app browsers so typos, truncated links, and unrelated `#anchor` URLs stay editable
    // in place without loading receiver runtime or bouncing to an external browser.
    const classified = classifyReceiveInput(this.entry, trimmed)
    const inAppBrowser = this.#options.inAppBrowser ?? null
    if (classified.kind === 'malformed-code') return 'malformed-code'
    if (classified.kind === 'pickup') {
      if (inAppBrowser) return this.#handoffPickup(inAppBrowser)
      return this.#submitPickup(classified.digits).then(pickupOutcome)
    }
    if (inAppBrowser !== null) {
      return this.#submitInAppKey(inAppBrowser, trimmed, classified)
    }
    if (classified.kind === 'invalid') return 'invalid'
    const capabilityInput = classified.kind === 'direct-url'
      ? classified.shareUrl
      : classified.bareKeyInput
    this.#openNormalLocation({ capabilityInput, pageUrl: this.#options.pageUrl })
    return 'accepted'
  }

  #handoffPickup(browser: InAppBrowser): 'accepted' {
    const url = pickupPageUrl(this.#options.pageUrl)
    this.#commitInAppHandoff(browser, { id: ++this.#intentId }, url, 'pickup')
    return 'accepted'
  }

  async #submitPickup(digits: string): Promise<PickupResult> {
    // Reserve synchronously so navigation or an edit during lazy loading wins.
    const prepared = await this.preparePickup()
    if (prepared.kind !== 'ready') return prepared
    const code = new prepared.client.PairingCode(digits)
    return prepared.client.receivePickup(prepared.intent, this.#options.pageUrl, code)
  }

  async preparePickup(): Promise<PickupPreparation> {
    if (this.#state.kind === 'disposed') return { kind: 'cancelled' }
    if (this.#options.inAppBrowser) return { kind: 'restricted' }
    if (this.#options.supportsPickup?.() === false) return { kind: 'unavailable' }
    const state = this.#state
    if ((state.kind === 'loading' || state.kind === 'failed') && state.intent) return { kind: 'blocked' }

    const previous = this.#pickup
    const controller = new AbortController()
    const operation = { id: ++this.#intentId }
    const record = (transition: PickupTransition) => this.#record(transition, operation)
    // Release the form immediately on cancellation even if an import stalls.
    let cancelLoad!: () => void
    const stopped = new Promise<null>(resolve => { cancelLoad = () => resolve(null) })
    const cancelled = () => {
      cancelLoad()
      record('pickup-cancelled')
    }
    controller.signal.addEventListener('abort', cancelled, { once: true })
    this.#pickup = controller
    previous?.abort()
    if (controller.signal.aborted) return { kind: 'cancelled' }
    const detach = () => {
      controller.signal.removeEventListener('abort', cancelled)
      if (this.#pickup === controller) this.#pickup = undefined
    }
    if (state.kind === 'unloaded' || state.kind === 'failed') this.#start(null, state.recoveryReason)
    const loaded = await this.#loadPickup(controller.signal, stopped).catch(() => null)
    if (controller.signal.aborted) return { kind: 'cancelled' }
    if (!loaded || loaded === 'blocked') {
      detach()
      const kind = loaded ?? 'unavailable'
      record(`pickup-${kind}`)
      return { kind }
    }
    const { runtime, client } = loaded
    const intent = client.pickupIntent(controller, runtime, detach, record)
    record('pickup-ready')
    return { kind: 'ready', intent, client }
  }

  async #loadPickup(signal: AbortSignal, stopped: Promise<null>) {
    if (this.#state.kind === 'loading') await Promise.race([this.#state.work, stopped])
    if (signal.aborted || this.#state.kind !== 'ready') return null
    const runtime = this.#state.runtime
    if (!runtime.canAcceptCapability()) return 'blocked' as const
    const client = await Promise.race([runtime.loadPickup(), stopped])
    if (!client || signal.aborted) return null
    return runtime.canAcceptCapability() ? { runtime, client } : 'blocked' as const
  }

  cancelSubmission(): void {
    this.#pendingHandoffId = null
    const previous = this.#pickup
    this.#pickup = undefined
    previous?.abort()
  }

  #openNormalLocation(location: CapturedLocation): void {
    this.#options.acceptDiagnostics(location)
    if (location.capabilityInput === null) return
    const intent = Object.freeze({ id: ++this.#intentId, location })
    if (this.#state.kind === 'ready') this.#state.runtime.openLocation(location)
    else if (this.#state.kind === 'loading') {
      this.#state = { ...this.#state, intent }
      this.#publish()
    } else this.#start(intent, 'missing-key')
  }

  readonly setDownloadsOpen = (open: boolean): void => {
    if (this.#state.kind === 'disposed') return
    const opening = open && !this.#downloadsOpen
    this.#downloadsOpen = open
    if (opening) {
      this.cancelSubmission()
      if (this.#state.kind === 'ready') void this.#state.runtime.refreshDownloads()
      else if (this.#state.kind === 'unloaded') this.#start(null, this.#state.recoveryReason)
    }
    this.#publish()
  }

  retry(): void {
    if (this.#state.kind === 'failed') this.#start(this.#state.intent, this.#state.recoveryReason)
  }

  cancelOpening(): void {
    this.cancelSubmission()
    if (this.#state.kind !== 'loading' && this.#state.kind !== 'failed') return
    if (this.#state.intent === null) return
    if (this.#downloadsOpen) {
      // Preserve the active loading or failed runtime state for the open Downloads sheet;
      // dropping to `unloaded` while `#downloadsOpen` is true would strand it on "Loading...".
      this.#state = { ...this.#state, intent: null, recoveryReason: 'cancelled' }
    } else {
      // Advance the ownership token so any in-flight runtime load settles as stale.
      this.#attempt += 1
      this.#state = { kind: 'unloaded', recoveryReason: 'cancelled' }
    }
    this.#publish()
  }

  async endAccess(cleanup?: () => Promise<void>): Promise<void> {
    const previous = this.#state
    if (previous.kind === 'disposed') return
    const operation = { id: ++this.#intentId }
    this.#state = { kind: 'unloaded', recoveryReason: 'enter-another' }
    this.#downloadsOpen = false
    this.cancelSubmission()
    if (previous.kind === 'ready') previous.stop()
    const closing = previous.kind === 'ready' ? previous.runtime.dispose() : undefined
    this.#record('access-ended', operation)
    this.#publish()
    try {
      await closing
      if (cleanup) {
        await cleanup()
        this.#record('cleanup-complete', operation)
      }
    } catch (error) {
      this.#record('cleanup-failed', operation)
      throw error
    }
  }

  async dispose(): Promise<void> {
    const previous = this.#state
    if (previous.kind === 'disposed') return
    this.#state = { kind: 'disposed' }
    this.cancelSubmission()
    this.#listeners.clear()
    this.#record('disposed', null)
    if (previous.kind === 'ready') {
      previous.stop()
      await previous.runtime.dispose()
    }
  }

  #openInAppLocation(browser: InAppBrowser, location: CapturedLocation): void {
    if (location.capabilityInput === null) {
      // Cancel any in-flight bare-key derivation without advancing the share intent counter.
      this.#pendingHandoffId = null
      if (this.#state.kind === 'handoff') {
        this.#state = { kind: 'unloaded', recoveryReason: 'missing-key' }
        this.#publish()
      }
      return
    }
    const intent = Object.freeze({ id: ++this.#intentId, location })
    // Address-bar links keep envelope-only handoff so truncated/corrupted share URLs still
    // reach the external browser's explicit failure card instead of silently dropping to idle.
    const classified = classifyShareHandoffLocation(location.capabilityInput)
    if (classified.kind === 'invalid') {
      this.#pendingHandoffId = null
      this.#record('handoff-rejected', intent, { handoffRejection: classified.reason })
      return
    }
    this.#pendingHandoffId = null
    this.#commitInAppHandoff(browser, intent, classified.shareUrl, 'direct-url')
  }

  #submitInAppKey(
    browser: InAppBrowser,
    trimmedInput: string,
    classified: CapabilitySubmissionClassification,
  ): ReceiveOutcome | Promise<ReceiveOutcome> {
    const intent = Object.freeze({
      id: ++this.#intentId,
      location: { capabilityInput: trimmedInput, pageUrl: this.#options.pageUrl },
    })
    if (classified.kind === 'invalid') {
      this.#pendingHandoffId = null
      this.#record('handoff-rejected', intent, { handoffRejection: classified.reason })
      return 'invalid'
    }
    if (classified.kind === 'direct-url') {
      this.#pendingHandoffId = null
      this.#commitInAppHandoff(browser, intent, classified.shareUrl, 'direct-url')
      return 'accepted'
    }
    // Keep full share-link opens synchronous (zero initial portal flash) and only
    // derive `/<shareId>` asynchronously when a bare key is submitted.
    this.#pendingHandoffId = intent.id
    return this.#resolveBareKeyHandoff(browser, intent, classified.bareKeyInput, this.#options.pageUrl)
  }

  async #resolveBareKeyHandoff(
    browser: InAppBrowser,
    intent: OpenIntent,
    capabilityInput: string,
    pageUrl: string,
  ): Promise<ReceiveOutcome> {
    try {
      const resolved = await resolveBareKeyShareHandoff(
        capabilityInput,
        pageUrl,
        this.#options.buildBareKeyHandoffUrl,
      )
      if (this.#state.kind === 'disposed' || this.#pendingHandoffId !== intent.id) return 'ignored'
      this.#pendingHandoffId = null
      if (resolved.kind === 'invalid') {
        this.#record('handoff-rejected', intent, { handoffRejection: resolved.reason })
        return 'invalid'
      }
      if (resolved.kind === 'failed') {
        this.#record('handoff-failed', intent, {
          handoffFailure: resolved.reason,
          ...(resolved.error === undefined ? {} : { error: resolved.error }),
        })
        return resolved.reason === 'webcrypto-unavailable' ? 'requires-full-link' : 'failed'
      }
      this.#commitInAppHandoff(browser, intent, resolved.shareUrl, resolved.resolution)
      return 'accepted'
    } catch (error: unknown) {
      if (this.#state.kind === 'disposed' || this.#pendingHandoffId !== intent.id) return 'ignored'
      this.#pendingHandoffId = null
      this.#record('handoff-failed', intent, {
        handoffFailure: 'share-id-resolution-failed',
        error,
      })
      return 'failed'
    }
  }

  #commitInAppHandoff(
    browser: InAppBrowser,
    intent: Pick<OpenIntent, 'id'>,
    url: string,
    resolution: ShareHandoffResolutionKind,
  ): void {
    const previous = this.#state
    const canUseMenuHandoff = this.#options.prepareHandoffUrl?.(url) ?? false
    const handoff: ExternalBrowserHandoff = Object.freeze({
      browser, url, kind: resolution === 'pickup' ? 'pickup' : 'share', canUseMenuHandoff,
    })
    if (previous.kind === 'handoff' && sameHandoff(previous.handoff, handoff)) {
      // Redundant location re-inspections for the active handoff are not new transitions.
      this.#downloadsOpen = false
      this.#publish()
      return
    }
    this.#downloadsOpen = false
    this.#state = { kind: 'handoff', handoff }
    if (previous.kind === 'ready') {
      previous.stop()
      void previous.runtime.dispose().catch(() => undefined)
    }
    this.#record('handoff', intent, { handoffResolution: resolution })
    this.#publish()
  }

  #start(intent: OpenIntent | null, recoveryReason: ShareRecoveryReason): void {
    const attempt = ++this.#attempt
    // Install the ownership token before invoking fallible or reentrant loaders.
    const work = Promise.resolve().then(() => this.#options.load()).then(create => {
      const pending = this.#state
      if (pending.kind !== 'loading' || pending.attempt !== attempt) return
      const runtime = create()
      const current = this.#state
      if (current.kind !== 'loading' || current.attempt !== attempt) {
        void runtime.dispose().catch(() => undefined)
        return
      }
      let stop = () => undefined as void
      try {
        stop = runtime.surface.subscribe(() => this.#publish())
        if (current.intent !== null) runtime.openLocation(current.intent.location)
        // Carry the idle recovery reason across background Downloads-only loads until a
        // runtime join transition explicitly overrides it.
        this.#state = { kind: 'ready', runtime, stop, fallbackReason: current.recoveryReason }
      } catch (error) {
        stop()
        void runtime.dispose().catch(() => undefined)
        throw error
      }
      this.#record('ready', current.intent)
      if (this.#downloadsOpen) void runtime.refreshDownloads()
      this.#publish()
    }).catch((error: unknown) => {
      const pending = this.#state
      if (pending.kind !== 'loading' || pending.attempt !== attempt) return
      this.#state = {
        kind: 'failed',
        attempt,
        intent: pending.intent,
        recoveryReason: pending.recoveryReason,
      }
      this.#record('failed', pending.intent, { error })
      this.#publish()
    })
    this.#state = { kind: 'loading', attempt, work, intent, recoveryReason }
    this.#record('loading', intent)
    this.#publish()
  }

  #record(
    transition: Parameters<DocumentOwnerOptions['record']>[0]['transition'],
    intent: Pick<OpenIntent, 'id'> | null,
    details?: Readonly<{
      readonly error?: unknown
      readonly handoffResolution?: ShareHandoffResolutionKind
      readonly handoffRejection?: ShareHandoffRejectionReason
      readonly handoffFailure?: ShareHandoffFailureReason
    }>,
  ): void {
    try {
      this.#options.record({
        attempt: this.#attempt,
        intentId: intent?.id ?? null,
        transition,
        ...(details?.handoffResolution === undefined ? {} : { handoffResolution: details.handoffResolution }),
        ...(details?.handoffRejection === undefined ? {} : { handoffRejection: details.handoffRejection }),
        ...(details?.handoffFailure === undefined ? {} : { handoffFailure: details.handoffFailure }),
        ...(details?.error === undefined ? {} : { error: details.error }),
      })
    } catch {
      // Diagnostic delivery cannot prevent a captured intent from reaching its owner.
    }
  }

  #idleProjection(reason: ShareRecoveryReason): Readonly<{
    readonly view: ReceiveEntry
    readonly recoveryReason: ShareRecoveryReason | null
  }> {
    if (this.entry !== 'share-recovery') return { view: this.entry, recoveryReason: null }
    return { view: 'share-recovery', recoveryReason: reason }
  }

  #projectView(state: Exclude<RuntimeState, { kind: 'disposed' }>): Readonly<{
    readonly view: DocumentSnapshot['view']
    readonly recoveryReason: ShareRecoveryReason | null
  }> {
    if (state.kind === 'handoff') return { view: 'open-in-browser', recoveryReason: null }
    if ((state.kind === 'loading' || state.kind === 'failed') && state.intent !== null) {
      return { view: 'opening', recoveryReason: null }
    }
    if (state.kind === 'ready') {
      const surface = state.runtime.surface.getSnapshot()
      if (surface === 'active') return { view: 'receiver', recoveryReason: null }
      return this.#idleProjection(surface === 'idle' ? state.fallbackReason : surface)
    }
    return this.#idleProjection(state.recoveryReason)
  }

  #publish(): void {
    const state = this.#state
    if (state.kind === 'disposed') return
    const { view, recoveryReason } = this.#projectView(state)
    const next: DocumentSnapshot = Object.freeze({
      view,
      recoveryReason,
      loading: state.kind === 'loading',
      failed: state.kind === 'failed',
      downloadsOpen: this.#downloadsOpen,
      runtime: state.kind === 'ready' ? state.runtime : null,
      handoff: state.kind === 'handoff' ? state.handoff : null,
    })
    if (sameSnapshot(next, this.#snapshot)) return
    this.#snapshot = next
    for (const listener of this.#listeners) listener()
  }
}
