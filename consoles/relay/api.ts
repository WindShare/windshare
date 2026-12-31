import { message, type Message } from '../ui/locale'
import { relayCopy } from './locales'
import { request, RequestError, type FaultMessage } from '../ui/request'

export interface Capabilities {
  contribution?: boolean
  owner_relay_priority?: boolean
  managed_turn?: boolean
  revocation_stops_shares?: boolean
  password_change?: boolean
}
export interface TURNLimits {
  hourly: number
  daily: number
}
interface TURNStatus {
  enabled: boolean
  limits: TURNLimits
  device_per_minute: number
  used: TURNLimits
}
export interface ContributionPolicy {
  enabled: boolean
  daily_bytes: number | null
  bytes_per_second: number | null
  connections: number | null
  host_uplink: number | null
}
export type ContributionPolicyChanges = Partial<ContributionPolicy>
export interface ContributionSettings {
  policy: ContributionPolicy
  defaults: { daily_bytes: number; connections: number }
  capacity: { senders: number; receivers: number; receiver_reserve_divisor: number }
  ceiling: { daily_bytes?: number | null; bytes_per_second?: number | null; connections?: number | null }
}
export interface Enrollment {
  enrollment_id: string
  user_code: string
  device_name: string
  expires_at: number
}
export interface Credential {
  credential_id: string
  source: 'node_owner' | 'owner_device' | 'service_key' | 'account_device' | 'configuration'
  name: string
  last_used_at: number | null
  revoked_at: number | null
}
interface CredentialCounts { issued: number; account_bound: number }
export interface CredentialCapacity { usage: CredentialCounts; limits: CredentialCounts }
interface ActiveCredentials extends CredentialCapacity { credentials: Credential[] }
interface CredentialHistory { credentials: Credential[]; next_cursor: string | null }
export type CredentialPage = ActiveCredentials | CredentialHistory
export interface ServiceCredential { url: string; access_key: string }

const MS_PER_SECOND = 1_000
const SECONDS_PER_MINUTE = 60

function slowDownMessage(fault: Readonly<Record<string, unknown>>): Message {
  const retryMs = fault.retry_after_ms
  if (typeof retryMs !== 'number' || !Number.isFinite(retryMs) || retryMs <= 0) {
    return message(relayCopy, 'slowDown')
  }
  const seconds = Math.ceil(retryMs / MS_PER_SECOND)
  if (seconds < SECONDS_PER_MINUTE) {
    return { format: locale => relayCopy[locale].slowDownSeconds(seconds) }
  }
  const minutes = Math.ceil(seconds / SECONDS_PER_MINUTE)
  return { format: locale => relayCopy[locale].slowDownMinutes(minutes) }
}

const messages: Readonly<Record<string, FaultMessage>> = {
  invalid_password: message(relayCopy, 'invalidPassword'),
  initialization_consumed: message(relayCopy, 'setupLinkUsed'),
  slow_down: slowDownMessage,
  server_busy: message(relayCopy, 'serverBusy'),
  access_denied: message(relayCopy, 'accessDenied'),
  already_completed: message(relayCopy, 'alreadyCompleted'),
  credential_capacity: message(relayCopy, 'credentialLimit'),
  invalid_name: message(relayCopy, 'invalidName'),
  invalid_request: message(relayCopy, 'invalidValues'),
  invalid_proxy_source: message(relayCopy, 'invalidProxySource'),
  origin_required: message(relayCopy, 'invalidRequestOrigin'),
  cross_site_request: message(relayCopy, 'invalidRequestOrigin'),
  json_required: message(relayCopy, 'invalidContentType'),
}

export class RelayClient {
  constructor(private readonly expired: () => void) {}

  private async call<T>(path: string, data?: unknown, signal?: AbortSignal) {
    try {
      return await request<T>('/api/' + path, { data, signal, messages })
    } catch (error) {
      if (!signal?.aborted && error instanceof RequestError && error.code === 'login_required') this.expired()
      throw error
    }
  }

  session = async (signal: AbortSignal) => {
    try {
      const result = await request<{ capabilities: Capabilities }>('/api/session', { signal, messages })
      return result.capabilities
    } catch (error) {
      if (error instanceof RequestError && error.code === 'uninitialized') return 'uninitialized' as const
      if (error instanceof RequestError && error.code === 'login_required') return null
      throw error
    }
  }
  signIn(password: string, token: string | null) {
    return this.call(token ? 'initialize' : 'login', token ? { password, token } : { password })
  }
  contribution = (signal: AbortSignal) => this.call<ContributionSettings>('contribution', undefined, signal)
  updateContribution = (changes: ContributionPolicyChanges) =>
    this.call<ContributionSettings>('contribution', changes)
  turnStatus = (signal: AbortSignal) => this.call<TURNStatus>('turn/status', undefined, signal)
  toggleTURN = (enabled: boolean) => this.call<TURNStatus>('turn/toggle', { enabled })
  updateTURNLimits = (limits: Partial<TURNLimits>) => this.call<TURNStatus>('turn/limits', limits)
  signOut = () => this.call('logout', {})
  changePassword = (currentPassword: string, newPassword: string) =>
    this.call('password', { current_password: currentPassword, new_password: newPassword })
  enrollments = async (signal: AbortSignal) => (await this.call<{ enrollments: Enrollment[] }>('enrollments', undefined, signal)).enrollments
  approve = (device: Enrollment) => this.call('enrollments/approve', { enrollment_id: device.enrollment_id, user_code: device.user_code })
  activeCredentials = (signal: AbortSignal) => this.call<ActiveCredentials>('credentials', undefined, signal)
  revokedCredentials = (signal: AbortSignal, after?: string) => this.call<CredentialHistory>(
    after === undefined ? 'credentials/revoked' : 'credentials/revoked?after=' + encodeURIComponent(after), undefined, signal,
  )
  createKey = async (name: string) => (await this.call<{ configuration: ServiceCredential }>('credentials', { name })).configuration
  revoke = (id: string, stop: boolean) => this.call<{ usage: CredentialCounts }>('credentials/revoke', { credential_id: id, terminate_shares: stop })
}
