import {
  defaultDonationConfig,
  emptyVisibilityCounts,
  type AdminDonationsFilter,
  type AdminVisibilityCounts,
  type DonationConfig,
  type DonationRecord,
} from '../../src/model'
import type { ApiFailure } from './api'
import type { FeedbackNotice, LocalizedText } from './chrome'
import type { SignOutFailure } from './sign-out'
import type { ProviderFilter, VisibilityFilter } from './donations-view'
import {
  loadInitialAppearance,
  loadInitialLocale,
  type Appearance,
  type Locale,
} from './preferences'
import { configToDraft, type SettingsDraft } from './settings-view'

export type AuthState =
  | { phase: 'signed_in' | 'signed_out' }
  | { phase: 'checking'; failure: ApiFailure | null }
  | { phase: 'signing_out'; failure: SignOutFailure | null }
export type ActiveTab = 'donations' | 'settings' | 'codes'

export interface AppState {
  locale: Locale
  appearance: Appearance
  auth: AuthState
  activeTab: ActiveTab
  loginBusy: boolean
  loginFeedback: FeedbackNotice | null
  afdianSyncConfigured: boolean
  config: DonationConfig
  settingsDraft: SettingsDraft
  settingsSaving: boolean
  settingsRefreshing: boolean
  settingsFeedback: FeedbackNotice | null
  counts: AdminVisibilityCounts
  items: DonationRecord[]
  nextCursor: string | null
  visibilityFilter: VisibilityFilter
  providerFilter: ProviderFilter
  searchQuery: string
  listLoading: boolean
  loadingMore: boolean
  syncingAfdian: boolean
  loadError: LocalizedText | null
  donationsNotice: FeedbackNotice | null
  busyIds: Set<string>
}

export function parseTabFromHash(): ActiveTab {
  if (window.location.hash === '#codes') return 'codes'
  return window.location.hash === '#settings' ? 'settings' : 'donations'
}

export function createInitialState(): AppState {
  const initialConfig = defaultDonationConfig()
  return {
    locale: loadInitialLocale(),
    appearance: loadInitialAppearance(),
    auth: { phase: 'checking', failure: null },
    activeTab: parseTabFromHash(),
    loginBusy: false,
    loginFeedback: null,
    afdianSyncConfigured: true,
    config: initialConfig,
    settingsDraft: configToDraft(initialConfig),
    settingsSaving: false,
    settingsRefreshing: false,
    settingsFeedback: null,
    counts: emptyVisibilityCounts(),
    items: [],
    nextCursor: null,
    visibilityFilter: 'all',
    providerFilter: 'all',
    searchQuery: '',
    listLoading: false,
    loadingMore: false,
    syncingAfdian: false,
    loadError: null,
    donationsNotice: null,
    busyIds: new Set<string>(),
  }
}

export function clearSignedOutState(state: AppState, feedback: FeedbackNotice | null): void {
  state.auth = { phase: 'signed_out' }
  state.items = []
  state.nextCursor = null
  state.counts = emptyVisibilityCounts()
  state.busyIds.clear()
  state.loginBusy = false
  state.settingsRefreshing = false
  state.loginFeedback = feedback
}

export function buildFilterPayload(state: AppState): AdminDonationsFilter | undefined {
  const visibility = state.visibilityFilter === 'all' ? undefined : state.visibilityFilter
  const provider = state.providerFilter === 'all' ? undefined : state.providerFilter
  const trimmedQuery = state.searchQuery.trim()
  const query = trimmedQuery.length > 0 ? trimmedQuery : undefined
  if (visibility === undefined && provider === undefined && query === undefined) {
    return undefined
  }
  return {
    ...(visibility === undefined ? {} : { visibility }),
    ...(provider === undefined ? {} : { provider }),
    ...(query === undefined ? {} : { query }),
  }
}
