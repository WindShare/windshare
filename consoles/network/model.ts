export type Zone = 'cn' | 'global'
export type Role = 'relay' | 'stun'
export interface Discovery { node_key: string; relay: string; roles: Role[]; stun: string[]; zone: Zone; region: string; capacity_mbps: number | null }
export interface Enrollment { url: string; node_key: string; alias: string; provider: string; zone: Zone; region: string; capacity_mbps: number; roles: Role[] }
export type Admission = 'accepting' | 'draining' | 'disabled'
export type FleetAction =
  | { kind: 'activate' | 'drain' }
  | { kind: 'disable' | 'remove'; early_cutoff: boolean }
export type NodeSpec = Omit<Enrollment, 'url'> & { relay: string }
export type NodeState = 'canary' | 'active' | 'draining' | 'disabled'
export interface RelayNode {
  key: number[]
  spec: NodeSpec
  state: NodeState
  admission: Admission
  anonymous: boolean
  policy_version: number
}
export type PolicyChange = { field: 'anonymous_sharing'; value: boolean }

export type NodeBuild =
  | { release: string; commit: string; dirty?: false }
  | { release?: undefined; commit: string; dirty?: boolean }
export interface PoolLoad {
  in_use: number
  limit: number
  standard_limit: number
  anonymous_limit: number
  refusals: number
}

export interface PublicConnectionLoad {
  senders: number
  receivers: number
  limit: number
  sender_limit: number
  refusals: number
}

export interface ConnectionLoad {
  senders: PoolLoad
  receivers: PoolLoad
  controls: PoolLoad
  attempt_rate_refusals?: number
  public?: PublicConnectionLoad
}

export interface ConnectionRefusals {
  senders: number
  receivers: number
  controls: number
  public?: number
  attempt_rate?: number
}

export interface LoadInterval {
  seconds: number
  average_egress_bps: number
  admission_refusals: number
  connection_refusals?: ConnectionRefusals
}

export interface LoadReport {
  created_at: number
  reported_at: number
  interval?: LoadInterval
  build?: NodeBuild
  load: {
    resident_shares: number
    applied_policy_version: number
    relay_budget?: { bytes: number; reset_day_utc: number }
    active_sessions: number
    forwarded_bytes: number
    admission_refusals: number
    wire_bytes: number
    connections?: ConnectionLoad
  }
}
export interface NodeDetails extends RelayNode { report: LoadReport | null; cutoff_ready: boolean; report_stale: boolean }
export interface NodePage { entries: NodeDetails[]; next_cursor: string | null }

export type PublicRelayState =
  | { state: 'enabled'; anonymous: boolean }
  | { state: 'budget_exhausted' }
  | { state: 'unavailable' }

export type SeedStatus = 'ok' | 'unreachable' | 'invalid_response'

export interface SeedObservation {
  alias: string
  status: SeedStatus
  valid_count: number
  rejected_count: number
}

export interface ObservedPeer {
  node_key: string
  relay: string
  ip_literal: boolean
  roles: Role[]
  stun: string[]
  public_relay: PublicRelayState
  capacity_mbps: number | null
  software_version?: string
  zone: string | null
  region: string | null
  provider: string | null
  operator: string | null
  issued_at: number
  expires_at: number
  observed_by: string[]
}

export interface CommunitySnapshot {
  sampled_at: number
  total_seed_count: number
  seeds: SeedObservation[]
  peers: ObservedPeer[]
}

export interface AccountSummary {
  id: number[]
  created_at: number
  username: string | null
  nickname: string | null
  email: string | null
  has_password: boolean
  today_bytes: number
  today_priority_seconds: number
}
export interface AccountPage { today_day: number; entries: AccountSummary[]; next_cursor: string | null }
export interface DailyUsage { day: number; bytes: number; priority_seconds: number }
export interface AccountDetails extends AccountSummary {
  today_day: number
  daily_limit_bytes: number
  daily_priority_seconds: number
  remaining_bytes: number
  blocked: boolean
  block_version: number
  entitlement_version: number
  recent_usage: DailyUsage[]
  has_older_usage: boolean
}

export interface NodeSetup { url: string; issuer: string; certificate: string }
interface MirrorFailures {
  consecutive: number
  fast_retries: 'available' | 'exhausted'
}
export type Delivery =
  | { state: 'delivered'; delivered_at_ms: number }
  | { state: 'pending'; mirror_failures?: MirrorFailures }
  | { state: 'failed'; mirror_failures: MirrorFailures }
  | { state: 'unavailable' }
export interface DirectoryRevision {
  generation: number
  serial: number
  digest: string
  kv_delivery: Delivery
}
export interface NodeSnapshot {
  node: NodeDetails
  directory: DirectoryRevision & { listed: boolean }
}
export interface NodeRemoval {
  removed: string
  directory: DirectoryRevision & { listed: false }
}
export type NodeCommit = NodeSnapshot | NodeRemoval
export interface FleetObservation {
  observation: number
}
export interface NodeReading<T extends NodeCommit | null = NodeSnapshot | null> extends FleetObservation {
  value: T
  receivedAt: number
}
export type NodeReceipt<T extends NodeCommit = NodeCommit> = NodeReading<T>
export interface Publication extends DirectoryRevision {
  expires: number
  validity: 'current' | 'expiring' | 'expired'
  keys: string[]
  expiring_certificates: { ticket: number | null; directory: number | null }
  setup?: NodeSetup
}
export type RegistrationMode = 'automatic' | 'proof_of_work' | 'email'
export interface Settings {
  registration: 'by_account_count' | RegistrationMode
  pow_bits: number
  daily_bytes: number
  daily_priority_seconds: number
  source_rate: Rate
  global_rate: Rate
}
export interface Rate { burst: number; refill_seconds: number }
export type SettingsChanges = Partial<Pick<Settings, 'registration' | 'pow_bits' | 'daily_bytes' | 'daily_priority_seconds'>> & {
  source_rate?: Partial<Rate>
  global_rate?: Partial<Rate>
}
type MailConfigurationFault = 'sender' | 'domain_unavailable' | 'domain_not_configured' | 'account_suspended' | 'plan'
type MailFailureReason = MailConfigurationFault | 'timeout' | 'not_ready' | 'rate_limit' | 'daily_limit'
  | 'delivery_not_allowed' | 'address_suppressed' | 'service_unavailable' | 'rejected'
type PublicDelivery =
  | { state: 'needs_test' | 'ready' }
  | { state: 'blocked'; at: number; reason: MailConfigurationFault }

export type MailReadiness =
  | { state: 'disabled'; reason: 'missing_sender' | 'invalid_sender' | 'invalid_binding' }
  | { state: 'configured'; sender: string; verified_at: number | null; delivery: PublicDelivery }

export interface PolicySnapshot {
  settings: Settings
  account_count: number
  registration_mode: RegistrationMode
  email_threshold: number
  mail: MailReadiness
  last_mail_failure: { at: number; reason: MailFailureReason } | null
}
export type Target = { kind: 'share' | 'account'; id: number[] }
export interface Blocks { version: number; shares: number[][]; accounts: number[][] }
export interface MilestoneReview { count: number; reached_at: number }
export type Service = 'registration' | 'login' | 'tickets' | 'accounts' | 'devices' | 'nodes'
export interface ApiCounts {
  requests: number
  server_errors: number
  rate_limited: number
}
interface RequestCounts extends ApiCounts {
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
export interface ActivityMinute extends ApiCounts {
  relay?: RelayMinute
  first_second: number
  last_second: number
  accounts_created: number
}
export interface Activity {
  sampled_at: number
  minutes: (ActivityMinute | null)[]
  window_seconds: number
  covered_seconds: number
  accounts_created: number
  total: RequestCounts
  services: (RequestCounts & { service: Service })[]
}
export interface DailyRelayUsage {
  day: number
  bytes: string
  accounts: number
}
export interface Overview extends FleetObservation {
  accounts_created_today: number | null
  daily_relay_usage: DailyRelayUsage[] | null
  directory: Publication
  activity: Activity
  account_count: number
}
export interface Snapshot extends PolicySnapshot, Overview {
  username: string | null
  csrf: string
  node_page: NodePage
  blocks: Blocks
  reviews: MilestoneReview[]
}
export interface FleetSnapshot extends Overview {
  node_page: NodePage
  nodePages: number
  receivedAt: number
}
export type ReceivedSnapshot = Snapshot & FleetSnapshot
export const GIB = 1024 ** 3
