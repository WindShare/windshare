import type { ApiCounts, DailyRelayUsage, Service } from '../model'

export type HistoryRange = 'hours' | 'days'

export interface HistoryReport {
  periods: Period[]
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

export interface Period {
  start: number
  coverage:
    | { state: 'none' }
    | { state: 'collecting' | 'complete'; minutes: number }
    | { state: 'partial'; complete: number; elapsed: number }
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
