export type Service = 'registration' | 'login' | 'tickets' | 'accounts' | 'devices' | 'nodes'
export type ApiOperation =
  | 'registration_send_email' | 'account_register' | 'account_login' | 'account_refresh_ticket'
  | 'profile_send_email' | 'account_set_password' | 'account_set_nickname' | 'account_verify_email'
  | 'account_revoke_credential' | 'device_preview' | 'device_approve'
  | 'node_report_usage' | 'node_sync_blocks' | 'node_sync_revocations'
export interface ApiCounts {
  requests: number
  server_errors: number
  rate_limited: number
}
export interface RequestCounts extends ApiCounts {
  challenges: number
  other_4xx: number
}
interface RelayMinute {
  reporting_relays: number
  active_sessions: number
  resident_shares: number
  intervals: {
    sampled_relays: number
    egress_bps: number
    admission_refusals: number
  } | null
}
interface LiveApi {
  accounts_created: number
  services: (RequestCounts & { service: Service })[]
}
export interface ActivityMinute extends LiveApi, RequestCounts {
  relay?: RelayMinute
  first_second: number
  last_second: number
}
export interface LastOperationError {
  operation: ApiOperation
  service: Service
  at: number
  subsequent_successes: number
}
export interface Activity extends LiveApi {
  sampled_at: number
  last_errors: LastOperationError[]
  minutes: (ActivityMinute | null)[]
  window_seconds: number
  covered_seconds: number
  total: RequestCounts
}
export interface DailyRelayUsage {
  day: number
  bytes: string
  accounts: number
}

export type HistoryRange = 'hours' | 'days'
export type HistoryTarget = { id: string; alias?: string; enrolled: boolean; start: number }

export interface TimeSpan {
  start: number
  end: number
}

export type GapKind = 'lost' | 'unknown'

export interface CapacityLeader {
  node_key: string
  alias: string | null
  peak: { start: number; bps: number; capacity_mbps: number; window: 'fiveSeconds' | 'heartbeat' }
  high_load_seconds: number | null
}

export interface HistoryReport {
  periods: Period[]
  capacity?: { leaders: CapacityLeader[]; partial: boolean }
  longest_timeout?: TimeSpan
  longest_gaps?: Partial<Record<GapKind, TimeSpan>>
  daily_relay_usage: DailyRelayUsage[] | null
}

export interface Comparison {
  nodes: Record<string, Period>
}

export interface ApiPeriod extends ApiCounts {
  accounts_created: number
  services: (ApiCounts & { service: Service })[]
  unclassified: ApiCounts | null
}

export type ApiReport = LiveApi | ApiPeriod

interface SampledCount {
  count: number
  sampled_seconds: number
}

export interface RefusalTotals {
  sampled_seconds: number
  senders: number
  receivers: number
  controls: number
  public?: SampledCount
  attempt_rate?: SampledCount
}

export interface CollectionMinutes {
  expected: number
  collected: number
  lost: number
  unknown: number
}

export type Reporting = {
  collection: CollectionMinutes
  heartbeat_minutes: number
  sampled_minutes: number
  timeout_seconds: number | null
} & (
  | { scope: 'fleet'; timed_out_nodes: number }
  | { scope: 'node'; alias: string; longest_timeout: TimeSpan | null }
)

export interface Period {
  start: number
  coverage: Reporting | null
  api_coverage?: CollectionMinutes
  api: ApiPeriod | null
  relay: {
    peak_active_sessions: number
    peak_resident_shares: number
    peak_5s?: { bps: number; capacity_mbps: number }
    full_pool_samples: number | null
    traffic: {
      egress_bytes: string
      peak_egress_bps: number
      peak_capacity_mbps: number | null
      average_egress_bps: number
      high_load_seconds: number
      sampled_seconds: number
      admission_refusals: number
      connection_refusals?: RefusalTotals
    } | null
  } | null
}
