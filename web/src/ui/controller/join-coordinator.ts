import {
  type CapabilityLifecycle,
  ShareAccess,
} from '../../application/browser-share/capability-lifecycle'
import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import { CapabilityNavigation } from '../../application/browser-share/capability-navigation'
import type {
  BrowsePage,
  BrowserReceiverGateway,
  JoinedBrowserShare,
} from '../../application/browser-share/gateway'
import type { JoinedShareObservation } from '../../application/browser-share/joined-observation'
import type { JoinTransition } from '../../application/receive/contracts'
import type { ReceiveCoordinator } from '../../application/receive/coordinator'
import { InitialJoinControl } from '../../receiver/initial-join'
import { isTerminalRecoveryFailure } from '../../receiver/recovery-failure'
import {
  idleReceiverSnapshot,
  joiningReceiverSnapshot,
  type SuspendedShareBrowse,
} from '../controller-state'
import { projectDraft } from '../draft/model'
import type { SelectionDraftScope } from '../draft/scope'
import type { ReceiverSnapshot, ShareIdentity, ShareJoinFailure, ShareSwitchFailure } from '../model'
import type { PreviewController } from '../preview-controller'
import type { ReceiverControllerOptions } from './contracts'
import { joinFailure } from './failures'
import type { BrowserNavigationCoordinator } from './navigation'

export interface ShareJoinCoordinatorOptions {
  readonly gateway: Pick<BrowserReceiverGateway, 'join'>
  readonly capabilityLifecycle: CapabilityLifecycle
  readonly receive: ReceiveCoordinator
  readonly browse: BrowserNavigationCoordinator
  readonly draftScope: SelectionDraftScope
  readonly joinedObservation: JoinedShareObservation
  readonly previews: PreviewController
  readonly cancelPendingReplacement: () => void
  readonly currentJoinedShare: () => JoinedBrowserShare | undefined
  readonly setJoinedShare: (joined: JoinedBrowserShare | undefined) => void
  readonly isDisposed: () => boolean
  readonly snapshot: () => ReceiverSnapshot
  readonly transition: <T>(change: () => T) => T
  readonly publish: (snapshot: ReceiverSnapshot) => void
  readonly recordIntent: (action: string) => void
  readonly requestReconnect: () => void
  readonly beginSelectionProjection: (joined: JoinedBrowserShare) => void
  readonly openAutomaticPhotoPreview: (joined: JoinedBrowserShare, share: ShareIdentity | null, page: BrowsePage) => void
  readonly recordFailure?: ReceiverControllerOptions['recordFailure']
  readonly trace?: ReceiverControllerOptions['trace']
}

/**
 * Owns capability join, replacement, cancellation, and rollback transitions.
 * Replacement joins suspend the committed share's view while keeping its session
 * alive, so both failure and user cancellation restore it atomically.
 */
export class ShareJoinCoordinator {
  readonly #options: ShareJoinCoordinatorOptions
  readonly #capabilityNavigation: CapabilityNavigation
  #comparing: ShareAccess | undefined
  #joinNavigation: AbortController | undefined
  #joinRecovery: InitialJoinControl | undefined
  #joinSessionId = 0
  #suspendedBrowse: SuspendedShareBrowse | undefined

  constructor(options: ShareJoinCoordinatorOptions) {
    this.#options = options
    this.#capabilityNavigation = new CapabilityNavigation(() => {
      const connectionKind = this.#options.snapshot().connection.kind
      return this.#joinNavigation !== undefined || connectionKind === 'connected' || connectionKind === 'reconnecting'
    })
  }

  get isJoining(): boolean {
    return this.#joinNavigation !== undefined
  }

  open(input: string, pageUrl: string): Promise<void> {
    const access = ShareAccess.fromInput(input, pageUrl)
    this.#discardComparison()
    this.#comparing = access
    return this.#capabilityNavigation.open(access.fingerprint, async () => {
      if (this.#options.isDisposed()) return 'blocked'
      const reason = this.#options.receive.shareNavigationBlockedReason()
      if (reason !== null) {
        this.#options.publish({ ...this.#options.snapshot(), error: { kind: 'blocked', reason } })
        return 'blocked'
      }
      this.#comparing = undefined
      return await this.#joinOwned(access) ? 'joined' : 'failed'
    }).then(decision => {
      if (this.#options.isDisposed()) return
      this.#options.recordIntent(`share-navigation-${decision}`)
      if (decision === 'reused' && this.#options.snapshot().connection.kind === 'reconnecting') {
        this.#options.requestReconnect()
      }
    }).finally(() => {
      if (this.#comparing === access) this.#discardComparison()
    })
  }

  canAcceptCapability(): boolean {
    return !this.#options.isDisposed() && this.#options.receive.shareNavigationBlockedReason() === null
  }

  acceptCapability(capability: Suite02CapabilityLink): boolean {
    if (!this.canAcceptCapability()) return false
    const access = ShareAccess.adopt(capability)
    this.#replace(access)
    // Publishing the joining stage can synchronously cancel or replace this visit.
    return this.#options.capabilityLifecycle.owns(access)
  }

  retry(): void {
    const access = this.#options.capabilityLifecycle.retryable
    if (!access || !this.canAcceptCapability()) return
    this.#options.recordIntent('retry-join')
    this.#replace(access)
  }

  #replace(access: ShareAccess): void {
    // A verified handoff must be owned before the receipt callback returns.
    // Its transport, not the asynchronous URL comparison, deduplicates delivery.
    this.#discardComparison()
    this.#capabilityNavigation.reset(access.fingerprint)
    void this.#joinOwned(access).catch(() => undefined)
  }

  #discardComparison(): void {
    this.#comparing?.release()
    this.#comparing = undefined
  }

  requestReconnect(): boolean {
    if (this.#joinRecovery === undefined) return false
    this.#joinRecovery.request('retry')
    return true
  }

  continueWaiting(): void {
    this.#joinRecovery?.request('continue')
  }

  cancel(): void {
    const navigation = this.#joinNavigation
    if (this.#options.isDisposed() || navigation === undefined) return
    const reason = new DOMException('Connection waiting cancelled', 'AbortError')
    this.#joinNavigation = undefined
    this.#joinRecovery = undefined
    this.#discardComparison()
    this.#options.capabilityLifecycle.discard()
    this.#capabilityNavigation.reset(this.#options.capabilityLifecycle.committedIdentity)
    navigation.abort(reason)
    this.#options.browse.cancel(reason)
    if (this.#restoreSuspendedShare(null)) return
    this.#options.capabilityLifecycle.clear()
    this.#capabilityNavigation.reset()
    const previous = this.#options.currentJoinedShare()
    if (this.#options.snapshot().share === null && previous !== undefined) {
      this.#options.setJoinedShare(undefined)
      this.#options.joinedObservation.close()
      previous.close().catch(() => undefined)
    }
    this.#options.browse.clearCatalog()
    this.#options.draftScope.reset()
    this.#options.receive.setForegroundConnection(null)
    this.#options.publish(idleReceiverSnapshot(this.#options.snapshot(), 'cancelled'))
  }

  /**
   * Leave a terminal initial-join failure and return to idle so DocumentOwner
   * drops the receiver surface back to share-recovery or the portal key form.
   */
  dismissFailure(): void {
    if (this.#options.isDisposed()) return
    const snapshot = this.#options.snapshot()
    if (snapshot.share !== null || snapshot.phase !== 'failed') return
    this.#discardComparison()
    this.#options.capabilityLifecycle.clear()
    this.#capabilityNavigation.reset()
    const previous = this.#options.currentJoinedShare()
    if (previous !== undefined) {
      this.#options.setJoinedShare(undefined)
      this.#options.joinedObservation.close()
      previous.close().catch(() => undefined)
    }
    this.#options.browse.clearCatalog()
    this.#options.draftScope.reset()
    this.#options.receive.setForegroundConnection(null)
    this.#options.recordIntent('dismiss-join-failure')
    this.#options.publish(idleReceiverSnapshot(snapshot, 'enter-another'))
  }

  async dispose(): Promise<void> {
    const suspended = this.#suspendedBrowse
    this.#suspendedBrowse = undefined
    this.#discardComparison()
    this.#options.capabilityLifecycle.clear()
    this.#capabilityNavigation.reset()
    this.#joinNavigation?.abort(new DOMException('Receiver disposed', 'AbortError'))
    this.#joinNavigation = undefined
    this.#joinRecovery = undefined
    await suspended?.joined.close()
  }

  #suspendCurrentShare(): void {
    this.#options.joinedObservation.close()
    const joined = this.#options.currentJoinedShare()
    // A superseding join inherits the original suspended visit.
    if (joined === undefined) return
    this.#options.setJoinedShare(undefined)
    const { share, joinSessionId, draft } = this.#options.snapshot()
    if (share === null) {
      // An unfinished root has no committed page to return to.
      void joined.close().catch(() => undefined)
      return
    }
    this.#suspendedBrowse = Object.freeze({ joined, joinSessionId, share, draftMode: draft.mode })
  }

  async #joinOwned(access: ShareAccess): Promise<boolean> {
    this.#options.capabilityLifecycle.stage(access)
    const navigation = new AbortController()
    const joinSessionId = ++this.#joinSessionId
    let candidate: JoinedBrowserShare | undefined
    let joinedReplacementInstalled = false
    this.#traceJoin('started', joinSessionId)
    try {
      const closingPreview = this.#options.transition(() => {
        const reason = new DOMException('A newer join replaced this one', 'AbortError')
        this.#joinNavigation?.abort(reason)
        this.#joinNavigation = navigation
        this.#joinRecovery = undefined
        this.#options.browse.cancel(reason)
        this.#options.cancelPendingReplacement()
        this.#suspendCurrentShare()
        this.#options.receive.suspendForNewShare()
        this.#options.publish(joiningReceiverSnapshot(this.#options.snapshot(), joinSessionId))
        return this.#options.previews.close()
      })
      // DocumentOwner needs the joining revision before asynchronous preview cleanup settles.
      await closingPreview
      navigation.signal.throwIfAborted()
      const recovery = new InitialJoinControl()
      this.#joinRecovery = recovery
      const joined = await this.#options.gateway.join(access.copyForJoin, navigation.signal, {
        control: recovery,
        onStopped: stop => { void this.#options.receive.observeStoppedShare(stop) },
        onState: ({ join, publicShareId }) => {
          if (this.#joinRecovery !== recovery || !this.#joinReplacementIsCurrent(navigation)) return
          this.#options.publish({ ...this.#options.snapshot(), joinSessionId, publicShareId, connection: { kind: 'idle', join } })
        },
      })
      candidate = joined
      if (!this.#joinReplacementIsCurrent(navigation)) {
        this.#traceJoin('stale_replacement', joinSessionId)
        return false
      }
      const previous = this.#suspendedBrowse?.joined
      this.#suspendedBrowse = undefined
      this.#options.capabilityLifecycle.commit(access)
      this.#options.setJoinedShare(joined)
      this.#options.draftScope.reset()
      this.#joinRecovery = undefined
      joinedReplacementInstalled = true
      await previous?.close().catch(() => undefined)
      if (!this.#joinReplacementIsCurrent(navigation)) return false
      this.#traceJoin('joined', joinSessionId)
      this.#options.joinedObservation.observe(joined, joinSessionId)
      this.#options.receive.warmCapabilities()
      await this.#openInitialBrowsePage(joined)
      return this.#joinReplacementIsCurrent(navigation)
    } catch (error) {
      this.#options.transition(() => this.#handleJoinFailure(error, access, navigation, joinSessionId))
      return false
    } finally {
      this.#finishJoinAttempt(navigation, candidate, joinedReplacementInstalled)
    }
  }

  async #openInitialBrowsePage(joined: JoinedBrowserShare): Promise<void> {
    const root = joined.rootDirectory()
    this.#options.browse.clearCatalog()
    await this.#options.browse.loadPage(root, 0, Object.freeze([root]))
    if (this.#options.currentJoinedShare() === joined && this.#options.browse.pageMatches(root)) {
      const share = this.#options.snapshot().share
      if (share?.kind === 'browser' && share.singleFolder) {
        this.#options.browse.openDirectory(share.homeDirectoryId)
      }
    }
  }

  #finishJoinAttempt(
    navigation: AbortController,
    candidate: JoinedBrowserShare | undefined,
    installed: boolean,
  ): void {
    if (this.#joinNavigation === navigation) {
      this.#joinNavigation = undefined
      this.#joinRecovery = undefined
    }
    if (candidate !== undefined && !installed) void candidate.close().catch(() => undefined)
  }

  #joinReplacementIsCurrent(navigation: AbortController): boolean {
    return this.#joinNavigation === navigation && !navigation.signal.aborted && !this.#options.isDisposed()
  }

  #handleJoinFailure(
    error: unknown,
    access: ShareAccess,
    navigation: AbortController,
    joinSessionId: number,
  ): void {
    if (!this.#joinReplacementIsCurrent(navigation)) {
      return
    }
    this.#joinNavigation = undefined
    this.#joinRecovery = undefined
    this.#reportJoinFailure(access.redactor.value(error))
    this.#traceJoin('failed', joinSessionId)
    const lifecycle = this.#options.capabilityLifecycle
    const cause = joinFailure(error, lifecycle.publicError(error, access))
    lifecycle.fail(access, cause.kind === 'open' && !isTerminalRecoveryFailure(error) ? 'retry' : 'discard')
    const attempted = this.#options.snapshot()
    const attemptedShareId = attempted.joinSessionId === joinSessionId ? attempted.publicShareId : null
    if (this.#restoreSuspendedShare({ kind: 'share-switch-failed', cause, attemptedShareId })) {
      this.#capabilityNavigation.restore(lifecycle.committedIdentity)
      return
    }
    this.#capabilityNavigation.restore(undefined)
    this.#fail(cause)
  }

  #restoreSuspendedShare(error: ShareSwitchFailure | null): boolean {
    const suspended = this.#suspendedBrowse
    if (!suspended) return false
    this.#suspendedBrowse = undefined
    const previous = suspended.joined
    const page = this.#options.browse.page
    const directory = this.#options.draftScope.directory
    if (page === undefined || directory === undefined) {
      void previous.close().catch(() => undefined)
      return false
    }
    this.#options.setJoinedShare(previous)
    this.#options.joinedObservation.observe(previous, suspended.joinSessionId)
    this.#options.beginSelectionProjection(previous)
    const draft = projectDraft(suspended.draftMode, directory, previous.selection, suspended.share)
    this.#options.publish({
      ...this.#options.snapshot(),
      share: suspended.share,
      draft,
      idleReason: null,
      replacementStatus: null,
      error,
    })
    this.#options.browse.publishPage(page)
    this.#options.openAutomaticPhotoPreview(previous, suspended.share, page)
    this.#traceJoin(error ? 'restored_after_failure' : 'restored_after_cancel', suspended.joinSessionId)
    return true
  }

  #fail(failure: ShareJoinFailure): void {
    let connection = this.#options.snapshot().connection
    // A failed replacement must not block downloads on the previously joined share.
    if (this.#options.currentJoinedShare() === undefined && failure.kind === 'relayAccessDenied') {
      connection = { kind: 'unavailable', reason: 'access-denied' }
      this.#options.receive.setForegroundConnection(connection)
    } else if (this.#options.currentJoinedShare() === undefined && connection.kind === 'idle' && connection.join !== undefined) {
      connection = { kind: 'idle' }
    }
    this.#options.publish({
      ...this.#options.snapshot(),
      phase: 'failed',
      idleReason: null,
      replacementStatus: null,
      connection,
      error: failure,
    })
  }

  #reportJoinFailure(error: unknown): void {
    try {
      this.#options.recordFailure?.({ stage: 'join', error })
    } catch {
      // Diagnostic sinks cannot affect join control flow.
    }
  }

  #traceJoin(transition: JoinTransition, joinSessionId: number): void {
    try {
      this.#options.trace?.current?.(Object.freeze({ name: 'join_transition', transition, joinSessionId }))
    } catch {
      // Diagnostic sinks cannot affect join control flow.
    }
  }
}
