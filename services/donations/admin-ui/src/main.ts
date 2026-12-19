import {
  type AdminConfigPatch,
  type AdminVisibilityCommand,
  type DonationConfig,
  type DonationRecord,
} from '../../src/model'
import { AdminApiClient, formatApiError, type ManualDonationPayload } from './api'
import {
  createWorkspaceBar,
  renderMasthead,
  renderSessionWait,
  type FeedbackNotice,
  type WorkspaceBarHandle,
  type WorkspaceBarOptions,
} from './chrome'
import {
  createDonationsView,
  type DonationsViewCallbacks,
  type DonationsViewHandle,
  type DonationsViewModel,
  type ProviderFilter,
  type VisibilityFilter,
} from './donations-view'
import type { DeliveredCodes } from './codes/delivered-codes'
import { createBrowserDeliveredCodes, type GeneratedCodesView } from './codes/view'
import { CodesWorkspace } from './codes/workspace'
import { h } from './dom'
import { openHideDialog } from './hide-dialog'
import { getCopy } from './locales'
import { renderLoginView } from './login-view'
import { openManualDonationDialog } from './manual-dialog'
import {
  applyAppearance,
  saveAppearance,
  saveLocale,
} from './preferences'
import { SessionExpiryCoordinator } from './session-expiry'
import { performManualSignOut } from './sign-out'
import {
  buildConfigPatch,
  configToDraft,
  createSettingsView,
  type SettingsDraft,
  type SettingsViewCallbacks,
  type SettingsViewHandle,
} from './settings-view'
import {
  buildFilterPayload,
  clearSignedOutState,
  createInitialState,
  parseTabFromHash,
  type ActiveTab,
  type AppState,
  type AuthState,
} from './state'

const SEARCH_DEBOUNCE_MS = 260

class DonationsAdminApp {
  private readonly state: AppState = createInitialState()
  private readonly api: AdminApiClient
  private readonly deliveredCodes: DeliveredCodes<GeneratedCodesView>
  private readonly sessionExpiry: SessionExpiryCoordinator
  private readonly mastheadSlot = h('div')
  private readonly mainEl = h('main', { id: 'main-content', attrs: { tabindex: '-1' } })
  private readonly preservedCodesSlot = h('div', {
    className: 'preserved-codes-slot',
    attrs: { hidden: true },
  })
  private readonly workspaceBarSlot = h('div')
  private readonly workspaceViewSlot = h('div')
  private readonly skipLink: HTMLAnchorElement

  private listAbort: AbortController | null = null
  private searchTimer: number | null = null
  private workspaceBar: WorkspaceBarHandle | null = null
  private donationsView: DonationsViewHandle | null = null
  private codes: CodesWorkspace | null = null
  private settingsView: SettingsViewHandle | null = null
  private activeDialog: HTMLDialogElement | null = null
  private mountedPhase: AuthState['phase'] | null = null
  private mountedTab: ActiveTab | null = null

  constructor(mount: HTMLElement) {
    applyAppearance(this.state.appearance)
    this.deliveredCodes = createBrowserDeliveredCodes(this.state.locale, () => {
      this.syncDeliveredCodesMount()
    })
    this.sessionExpiry = new SessionExpiryCoordinator({
      isActiveSession: () => this.state.auth.phase === 'signed_in',
      isGeneratingCodes: () => this.codes?.generating === true,
      clearCredentials: () => this.api.clearCsrf(),
      expireSession: () => {
        this.leaveWorkspace('expired')
        this.transitionToSignedOut({ kind: 'warning', format: t => t.sessionExpired })
      },
    })
    this.api = new AdminApiClient(() => {
      this.sessionExpiry.notifyExpired()
    })

    this.skipLink = h('a', {
      className: 'skip',
      attrs: { href: '#main-content' },
      on: {
        click: event => {
          event.preventDefault()
          this.mainEl.focus()
        },
      },
    })
    mount.replaceChildren(this.skipLink, this.mastheadSlot, this.mainEl)

    window.addEventListener('hashchange', () => {
      const nextTab = parseTabFromHash()
      if (this.state.activeTab === nextTab) return
      this.state.activeTab = nextTab
      this.render()
    })
  }

  start(): void {
    void this.probeSession()
  }

  private syncPreservedCodesSlot(): void {
    const panel = this.deliveredCodes.preservedView()?.element ?? null
    if (panel === null) {
      this.preservedCodesSlot.replaceChildren()
      this.preservedCodesSlot.hidden = true
    } else {
      if (this.preservedCodesSlot.firstElementChild !== panel) {
        this.preservedCodesSlot.replaceChildren(panel)
      }
      this.preservedCodesSlot.hidden = false
    }
    this.preservedCodesSlot.parentElement?.classList.toggle('has-preserved-codes', panel !== null)
  }

  private syncDeliveredCodesMount(): void {
    this.syncPreservedCodesSlot()
    this.codes?.syncTopSlot()
  }

  private leaveWorkspace(reason: 'expired' | 'manual'): void {
    this.sessionExpiry.cancel()
    if (this.searchTimer !== null) {
      window.clearTimeout(this.searchTimer)
      this.searchTimer = null
    }
    this.codes?.dispose()
    this.codes = null
    if (reason === 'expired') {
      this.deliveredCodes.onSessionExpired()
    } else {
      this.deliveredCodes.discard()
    }
    this.listAbort?.abort()
    this.listAbort = null
    this.activeDialog?.close()
    this.activeDialog?.remove()
    this.activeDialog = null
  }

  private transitionToSignedOut(feedback: FeedbackNotice | null): void {
    this.api.clearCsrf()
    clearSignedOutState(this.state, feedback)
    this.render()
  }

  private applyServerConfig(nextConfig: DonationConfig): void {
    const evaluation = buildConfigPatch(this.state.config, this.state.settingsDraft)
    const wasDirty = !evaluation.valid || evaluation.dirty
    this.state.config = nextConfig
    if (!wasDirty) {
      this.state.settingsDraft = configToDraft(nextConfig)
    }
  }

  private makeDonationsModel(): DonationsViewModel {
    return {
      locale: this.state.locale,
      t: getCopy(this.state.locale),
      items: this.state.items,
      counts: this.state.counts,
      config: this.state.config,
      nextCursor: this.state.nextCursor,
      visibilityFilter: this.state.visibilityFilter,
      providerFilter: this.state.providerFilter,
      searchQuery: this.state.searchQuery,
      loading: this.state.listLoading,
      loadingMore: this.state.loadingMore,
      busyIds: this.state.busyIds,
      afdianSyncConfigured: this.state.afdianSyncConfigured,
      loadError: this.state.loadError,
      notice: this.state.donationsNotice,
    }
  }

  private activeTabRefreshing(): boolean {
    if (this.state.activeTab === 'codes') return this.codes?.refreshing === true
    if (this.state.activeTab === 'settings') return this.state.settingsRefreshing
    return this.state.listLoading
  }

  private activeTabRefreshDisabled(): boolean {
    if (this.state.activeTab === 'codes') return this.codes?.busy === true
    if (this.state.activeTab === 'settings') return this.state.settingsSaving
    return this.state.syncingAfdian
  }

  private syncWorkspaceBar(): void {
    if (this.state.auth.phase !== 'signed_in') return
    const options: WorkspaceBarOptions = {
      activeTab: this.state.activeTab,
      pendingCount: this.state.counts.pending_review,
      settingsAttention:
        this.state.config.requireManualReview || this.state.config.cryptoCheckoutPaused,
      afdianSyncConfigured: this.state.afdianSyncConfigured,
      syncing: this.state.activeTab === 'donations' && this.state.syncingAfdian,
      refreshing: this.activeTabRefreshing(),
      refreshDisabled: this.activeTabRefreshDisabled(),
      t: getCopy(this.state.locale),
    }
    if (this.workspaceBar === null) {
      this.workspaceBar = createWorkspaceBar(options, {
        onOpenManualDialog: () => this.openManualDialog(),
        onSyncAfdian: () => void this.handleSyncAfdian(),
        onRefresh: () => void this.refreshActiveTab(),
      })
      this.workspaceBarSlot.replaceChildren(this.workspaceBar.element)
    } else {
      this.workspaceBar.update(options)
    }
  }

  private renderMastheadAndChrome(): void {
    const t = getCopy(this.state.locale)
    document.documentElement.lang = this.state.locale
    document.title = `${t.areaTitle} · WindShare`
    this.skipLink.textContent = t.skip
    this.mastheadSlot.replaceChildren(
      renderMasthead({
        locale: this.state.locale,
        appearance: this.state.appearance,
        authenticated: this.state.auth.phase === 'signed_in',
        t,
        onSelectLocale: next => {
          this.state.locale = next
          saveLocale(next)
          this.deliveredCodes.setLocale(next)
          this.render()
        },
        onSelectAppearance: next => {
          this.state.appearance = next
          saveAppearance(next)
          this.renderMastheadAndChrome()
        },
        onSignOut: () => void this.handleSignOut(),
      }),
    )
    this.syncWorkspaceBar()
  }

  private renderSignedInWorkspace(): void {
    if (this.mountedPhase !== 'signed_in') {
      const workspace = h('div', { className: 'workspace' }, this.workspaceBarSlot, this.workspaceViewSlot)
      this.mainEl.replaceChildren(workspace)
      this.mountedPhase = 'signed_in'
      this.mountedTab = null
    }

    if (this.mountedTab === 'codes' && this.state.activeTab !== 'codes') {
      this.codes?.onLeave()
    }

    if (this.state.activeTab === 'donations') {
      if (this.donationsView === null) {
        this.donationsView = createDonationsView(this.makeDonationsModel(), this.donationsCallbacks())
      } else {
        this.donationsView.update(this.makeDonationsModel())
      }
      if (this.mountedTab !== 'donations') {
        this.workspaceViewSlot.replaceChildren(this.donationsView.element)
        this.mountedTab = 'donations'
      }
      return
    }

    if (this.state.activeTab === 'codes') {
      this.codes ??= new CodesWorkspace(this.api.codes, this.state.locale, this.deliveredCodes, {
        onChromeChange: () => {
          if (this.state.activeTab === 'codes') this.syncWorkspaceBar()
        },
        onGenerateSettled: () => this.sessionExpiry.onGenerationSettled(),
      })
      this.codes.setLocale(this.state.locale)
      if (this.mountedTab !== 'codes') {
        this.workspaceViewSlot.replaceChildren(this.codes.element)
        this.mountedTab = 'codes'
        this.codes.onEnter()
        this.syncWorkspaceBar()
      }
      return
    }

    const settingsModel = {
      t: getCopy(this.state.locale),
      savedConfig: this.state.config,
      draft: this.state.settingsDraft,
      saving: this.state.settingsSaving,
      feedback: this.state.settingsFeedback,
    }
    if (this.settingsView === null) {
      this.settingsView = createSettingsView(settingsModel, this.settingsCallbacks())
    } else {
      this.settingsView.update(settingsModel)
    }
    if (this.mountedTab !== 'settings') {
      this.workspaceViewSlot.replaceChildren(this.settingsView.element)
      this.mountedTab = 'settings'
    }
  }

  private renderSessionStatus(auth: Extract<AuthState, { phase: 'checking' | 'signing_out' }>): HTMLElement {
    const t = getCopy(this.state.locale)
    if (auth.phase === 'checking') {
      return renderSessionWait(auth.failure ? t.openFailed : t.opening, t, auth.failure && {
        message: formatApiError(auth.failure, t), label: t.retry, run: () => void this.probeSession(),
      })
    }
    const failure = auth.failure
    if (!failure) return renderSessionWait(t.signingOut, t, null)
    // Start a fresh workspace so pending requests and cached data cannot cross sessions.
    if (failure.recovery === 'refresh_session') {
      return renderSessionWait(t.signOutFailed, t, {
        message: t.sessionChanged, label: t.refreshSession, run: () => window.location.reload(),
      })
    }
    return renderSessionWait(t.signOutFailed, t, {
      message: formatApiError(failure.cause, t), label: t.retry, run: () => void this.handleSignOut(),
    })
  }

  private render(): void {
    const t = getCopy(this.state.locale)
    this.renderMastheadAndChrome()

    const auth = this.state.auth
    if (auth.phase === 'checking' || auth.phase === 'signing_out') {
      this.mountedPhase = auth.phase
      this.mountedTab = null
      this.mainEl.replaceChildren(this.renderSessionStatus(auth))
      return
    }
    if (auth.phase === 'signed_out') {
      this.mountedPhase = 'signed_out'
      this.mountedTab = null
      this.syncPreservedCodesSlot()
      this.mainEl.replaceChildren(
        renderLoginView({
          t,
          busy: this.state.loginBusy,
          feedback: this.state.loginFeedback,
          preservedCodesSlot: this.preservedCodesSlot,
          onSubmit: password => void this.handleLogin(password),
        }),
      )
      return
    }
    this.renderSignedInWorkspace()
  }

  private async loadDonations(reset: boolean): Promise<boolean> {
    if (this.state.auth.phase !== 'signed_in') return false
    if (reset) {
      this.listAbort?.abort()
      this.listAbort = new AbortController()
      this.state.listLoading = true
      this.state.loadError = null
    } else {
      if (this.state.loadingMore || this.state.nextCursor === null) return false
      this.state.loadingMore = true
    }
    this.render()

    const signal = reset ? this.listAbort?.signal : undefined
    const filter = buildFilterPayload(this.state)
    const res = await this.api.listDonations(
      {
        ...(reset ? {} : { after: this.state.nextCursor }),
        ...(filter === undefined ? {} : { filter }),
      },
      signal,
    )

    if (reset) this.state.listLoading = false
    else this.state.loadingMore = false

    if (this.state.auth.phase !== 'signed_in') return false
    if (res === null) {
      this.render()
      return false
    }
    if (!res.ok) {
      this.state.loadError = t => formatApiError(res, t)
      this.render()
      return false
    }

    this.applyServerConfig(res.data.config)
    this.state.counts = res.data.counts
    this.state.items = reset ? [...res.data.items] : [...this.state.items, ...res.data.items]
    this.state.nextCursor = res.data.nextCursor
    this.render()
    return true
  }

  private async handleModeration(
    record: DonationRecord,
    command: AdminVisibilityCommand,
  ): Promise<string | null> {
    if (this.state.busyIds.has(record.id)) return null
    this.state.busyIds.add(record.id)
    this.render()

    const res = await this.api.moderate(record.id, command)
    this.state.busyIds.delete(record.id)
    if (res === null) return null

    if (!res.ok) {
      const errorText = formatApiError(res, getCopy(this.state.locale))
      if (command.action !== 'hide') {
        this.state.donationsNotice = { kind: 'error', format: t => formatApiError(res, t) }
        this.render()
      }
      return errorText
    }

    this.state.counts = res.data.counts
    const updated = res.data.record
    const stillMatches = this.state.visibilityFilter === 'all'
      || this.state.visibilityFilter === updated.visibility.kind
    this.state.items = stillMatches
      ? this.state.items.map(item => (item.id === updated.id ? updated : item))
      : this.state.items.filter(item => item.id !== updated.id)

    this.state.donationsNotice = {
      kind: 'success',
      format: t => {
        if (command.action === 'approve') return t.approvedNotice
        if (command.action === 'hide') return t.hiddenNotice
        return t.restoredNotice
      },
    }
    this.render()
    return null
  }

  private async handleSyncAfdian(): Promise<void> {
    if (this.state.syncingAfdian || !this.state.afdianSyncConfigured) return
    this.state.syncingAfdian = true
    this.state.donationsNotice = null
    this.render()

    const res = await this.api.syncAfdian()
    this.state.syncingAfdian = false
    if (res === null) return

    if (!res.ok) {
      this.state.donationsNotice = { kind: 'error', format: t => formatApiError(res, t) }
      this.render()
      return
    }

    const { committed, deduplicated, deferred } = res.data
    this.state.donationsNotice = {
      kind: deferred > 0 ? 'warning' : 'success',
      format: t => t.syncedNotice(committed, deduplicated, deferred),
    }
    await this.loadDonations(true)
  }

  private async handleCreateManualDonation(
    payload: ManualDonationPayload,
    idempotencyKey: string,
  ): Promise<string | null> {
    const res = await this.api.createManualDonation(payload, idempotencyKey)
    if (res === null) return null
    if (!res.ok) {
      if (res.error === 'idempotency_key_conflict') {
        void this.loadDonations(true)
      }
      return formatApiError(res, getCopy(this.state.locale))
    }

    this.state.counts = res.data.counts
    this.state.donationsNotice = { kind: 'success', format: t => t.manualCreatedNotice }
    if (this.state.activeTab !== 'donations') {
      this.state.activeTab = 'donations'
      window.location.hash = '#donations'
    }
    void this.loadDonations(true)
    return null
  }

  private openManualDialog(): void {
    this.activeDialog?.close()
    this.activeDialog?.remove()
    this.activeDialog = openManualDonationDialog({
      t: getCopy(this.state.locale),
      onSubmit: (payload, idempotencyKey) => this.handleCreateManualDonation(payload, idempotencyKey),
      onClose: () => {
        this.activeDialog = null
      },
    })
  }

  private async handleSaveSettings(patch: AdminConfigPatch): Promise<void> {
    if (this.state.settingsSaving) return
    this.state.settingsSaving = true
    this.state.settingsFeedback = null
    this.render()

    const res = await this.api.patchConfig(patch)
    this.state.settingsSaving = false
    if (res === null) return

    if (!res.ok) {
      this.state.settingsFeedback = { kind: 'error', format: t => formatApiError(res, t) }
      this.render()
      return
    }

    this.state.config = res.data.config
    this.state.settingsDraft = configToDraft(res.data.config)
    this.state.settingsFeedback = { kind: 'success', format: t => t.settingsSaved }
    this.render()
  }

  private trackSession(csrf: string, expiresInSeconds: number): void {
    this.api.setCsrf(csrf)
    this.sessionExpiry.track(expiresInSeconds)
  }

  private async refreshActiveTab(): Promise<void> {
    if (this.state.activeTab === 'codes') this.codes?.refresh()
    else if (this.state.activeTab === 'settings') await this.refreshSettings()
    else await this.loadDonations(true)
  }

  private async refreshSettings(): Promise<void> {
    if (this.state.settingsRefreshing || this.state.settingsSaving) return
    this.state.settingsRefreshing = true
    this.state.settingsFeedback = null
    this.render()

    const res = await this.api.checkSession()
    this.state.settingsRefreshing = false
    if (this.state.auth.phase !== 'signed_in') return
    if (res.ok) {
      this.trackSession(res.data.csrfToken, res.data.expiresInSeconds)
      this.state.afdianSyncConfigured = res.data.afdianSyncConfigured
      this.applyServerConfig(res.data.config)
    } else if (res.status === 401) {
      this.sessionExpiry.notifyExpired()
      return
    } else {
      this.state.settingsFeedback = { kind: 'error', format: t => formatApiError(res, t) }
    }
    this.render()
  }

  private async handleLogin(password: string): Promise<void> {
    if (password.length === 0) {
      this.state.loginFeedback = { kind: 'error', format: t => t.errors.requiredPassword }
      this.render()
      return
    }
    this.state.loginBusy = true
    this.state.loginFeedback = null
    this.render()

    const res = await this.api.login(password)
    this.state.loginBusy = false
    if (!res.ok) {
      this.state.loginFeedback = { kind: 'error', format: t => formatApiError(res, t) }
      this.render()
      return
    }

    this.trackSession(res.data.csrfToken, res.data.expiresInSeconds)
    this.state.afdianSyncConfigured = res.data.afdianSyncConfigured
    this.deliveredCodes.onSignedIn()
    if (this.deliveredCodes.hasUnsaved() && this.state.activeTab !== 'codes') {
      this.state.activeTab = 'codes'
      window.location.hash = '#codes'
    }
    this.state.auth = { phase: 'signed_in' }
    this.state.loginFeedback = null
    this.state.donationsNotice = null
    this.state.settingsFeedback = null
    this.render()
    await this.loadDonations(true)
  }

  private async handleSignOut(): Promise<void> {
    await performManualSignOut({
      isSigningOut: () => this.state.auth.phase === 'signing_out' && this.state.auth.failure === null,
      isGeneratingCodes: () => this.codes?.generating === true,
      hasUnsavedCodes: () => this.deliveredCodes.hasUnsaved(),
      confirm: reason => {
        const t = getCopy(this.state.locale)
        return window.confirm(
          reason === 'generating_codes'
            ? t.confirmSignOutGeneratingCodes
            : t.confirmSignOutUnsavedCodes,
        )
      },
      beginSignOut: () => {
        // Hide private content immediately, but keep the CSRF token until
        // revocation is acknowledged so a failed request can be retried.
        if (this.state.auth.phase === 'signed_in') this.leaveWorkspace('manual')
        this.state.auth = { phase: 'signing_out', failure: null }
        this.render()
      },
      logout: () => this.api.logout(),
      signOutFailed: failure => {
        this.state.auth = { phase: 'signing_out', failure }
        this.render()
      },
      finishSignOut: () => this.transitionToSignedOut({ kind: 'success', format: t => t.signedOut }),
    })
  }

  private async probeSession(): Promise<void> {
    this.state.auth = { phase: 'checking', failure: null }
    this.render()

    const res = await this.api.checkSession()
    if (res.ok) {
      this.trackSession(res.data.csrfToken, res.data.expiresInSeconds)
      this.state.afdianSyncConfigured = res.data.afdianSyncConfigured
      this.state.config = res.data.config
      this.state.settingsDraft = configToDraft(res.data.config)
      this.state.auth = { phase: 'signed_in' }
      this.render()
      await this.loadDonations(true)
      return
    }
    if (res.status === 401) {
      this.transitionToSignedOut(null)
      return
    }
    if (res.error === 'admin_not_configured') {
      this.transitionToSignedOut({ kind: 'error', format: t => formatApiError(res, t) })
      return
    }
    this.state.auth = { phase: 'checking', failure: res }
    this.render()
  }

  private resetListAndReload(): void {
    this.state.items = []
    this.state.nextCursor = null
    void this.loadDonations(true)
  }

  private donationsCallbacks(): DonationsViewCallbacks {
    return {
      onSelectVisibility: (filter: VisibilityFilter) => {
        if (this.state.visibilityFilter === filter) return
        this.state.visibilityFilter = filter
        this.resetListAndReload()
      },
      onSelectProvider: (provider: ProviderFilter) => {
        if (this.state.providerFilter === provider) return
        this.state.providerFilter = provider
        this.resetListAndReload()
      },
      onSearchChange: (query: string) => {
        this.state.searchQuery = query
        if (this.searchTimer !== null) window.clearTimeout(this.searchTimer)
        this.searchTimer = window.setTimeout(() => {
          this.searchTimer = null
          this.resetListAndReload()
        }, SEARCH_DEBOUNCE_MS)
      },
      onResetFilters: () => {
        if (this.searchTimer !== null) {
          window.clearTimeout(this.searchTimer)
          this.searchTimer = null
        }
        this.state.visibilityFilter = 'all'
        this.state.providerFilter = 'all'
        this.state.searchQuery = ''
        this.resetListAndReload()
      },
      onRetryLoad: () => void this.loadDonations(true),
      onLoadMore: () => void this.loadDonations(false),
      onOpenManualDialog: () => this.openManualDialog(),
      onSyncAfdian: () => void this.handleSyncAfdian(),
      onApprove: (record: DonationRecord) => void this.handleModeration(record, { action: 'approve' }),
      onRestore: (record: DonationRecord) => void this.handleModeration(record, { action: 'restore' }),
      onRequestHide: (record: DonationRecord) => {
        this.activeDialog?.close()
        this.activeDialog?.remove()
        this.activeDialog = openHideDialog({
          record,
          t: getCopy(this.state.locale),
          onSubmit: reason => this.handleModeration(record, { action: 'hide', reason }),
          onClose: () => {
            this.activeDialog = null
          },
        })
      },
      onDismissNotice: () => {
        this.state.donationsNotice = null
        this.render()
      },
    }
  }

  private settingsCallbacks(): SettingsViewCallbacks {
    return {
      onDraftChange: (draft: SettingsDraft) => {
        this.state.settingsDraft = draft
        this.state.settingsFeedback = null
        this.render()
      },
      onDiscard: () => {
        this.state.settingsDraft = configToDraft(this.state.config)
        this.state.settingsFeedback = null
        this.render()
      },
      onSave: (patch: AdminConfigPatch) => void this.handleSaveSettings(patch),
      onDismissFeedback: () => {
        this.state.settingsFeedback = null
        this.render()
      },
    }
  }
}

const mount = document.getElementById('root')
if (mount !== null) {
  new DonationsAdminApp(mount).start()
}
