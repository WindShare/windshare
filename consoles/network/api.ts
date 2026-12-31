import { message, MessageError, type Message } from '../ui/locale'
import { networkCopy } from './locales'
import { request, RequestError, type FaultMessage, type RequestOptions } from '../ui/request'
import { encode } from './identity'
import type { Comparison, HistoryRange, HistoryReport, Quota } from './trends/model'
import { derivePasswordVerifier, isValidLoginPassword, isValidNewPassword, normalizeUsername } from './auth/password'
import type { AccountDetails, AccountPage, AccountSummary, Blocks, CommunitySnapshot, Discovery, Enrollment, MilestoneReview, NodeDetails, NodePage, NodeCommit, NodeReading, NodeReceipt, NodeSnapshot, FleetObservation, Overview, FleetAction, PolicyChange, PolicySnapshot, SettingsChanges, Snapshot, Target } from './model'

// The authority can spend 15 seconds waiting for the provider before replying.
const PUBLIC_MAIL_SEND_TIMEOUT_MS = 20_000
type WriteOptions = Pick<RequestOptions, 'method' | 'messages' | 'timeoutMs'>

function nodeHttpStatus(fault: Readonly<Record<string, unknown>>): Message {
  const status = typeof fault.status === 'number' && Number.isInteger(fault.status) ? fault.status : null
  return status === null
    ? message(networkCopy, 'nodeHttpError')
    : { format: locale => networkCopy[locale].nodeHttpStatus(status) }
}

function publicMailRateLimit(fault: Readonly<Record<string, unknown>>): Message {
  const seconds = fault.retry_after
  if (typeof seconds !== 'number' || !Number.isSafeInteger(seconds) || seconds <= 0) {
    return message(networkCopy, 'rateLimited')
  }
  // The notice stays visible until the next action, so keep its deadline fixed across renders.
  const retryAt = new Date(Date.now() + seconds * 1000)
  return { format: locale => networkCopy[locale].retryMailAt(retryAt.toLocaleTimeString(locale)) }
}

const messages: Readonly<Record<string, FaultMessage>> = {
  relay_bound: message(networkCopy, 'relayBound'),
  stun_bound: message(networkCopy, 'stunBound'),
  listing_changed: message(networkCopy, 'listingChanged'),
  alias_bound: message(networkCopy, 'aliasBound'),
  node_settings_changed: message(networkCopy, 'nodeSettingsChanged'),
  drain_pending: message(networkCopy, 'drainPending'),
  invalid_node_url: message(networkCopy, 'invalidNodeUrl'),
  reserved_node_host: message(networkCopy, 'reservedNodeHost'),
  node_dns_failed: message(networkCopy, 'nodeDnsFailed'),
  node_non_public_address: message(networkCopy, 'nodeNonPublicAddress'),
  node_unreachable: message(networkCopy, 'nodeUnreachable'),
  node_redirect_refused: message(networkCopy, 'nodeRedirectRefused'),
  node_http_status: nodeHttpStatus,
  node_invalid_descriptor: message(networkCopy, 'nodeInvalidDescriptor'),
  authority_mismatch: message(networkCopy, 'authorityMismatch'),
  node_descriptor_expired: message(networkCopy, 'nodeDescriptorExpired'),
  node_descriptor_mismatch: message(networkCopy, 'nodeDescriptorMismatch'),
  credentials: message(networkCopy, 'invalidCredentials'),
  initialization_consumed: message(networkCopy, 'setupLinkUsed'),
  rate_limited: message(networkCopy, 'rateLimited'),
  invalid_email: message(networkCopy, 'invalidTestMailbox'),
  unsupported_email: message(networkCopy, 'invalidTestMailbox'),
  public_mail_required: message(networkCopy, 'publicMailRequired'),
  email_delivery_unavailable: message(networkCopy, 'mailUnavailable'),
  email_delivery_timeout: message(networkCopy, 'mailTimedOut'),
  email_code_incorrect: message(networkCopy, 'wrongMailCode'),
  email_code_rejected: message(networkCopy, 'expiredMailCode'),
  account_not_found: message(networkCopy, 'accountNotFound'),
  invalid: message(networkCopy, 'invalidValues'),
  csrf: message(networkCopy, 'sessionChanged'),
}

export class AuthorityClient {
  private csrf = ''
  private username: string | null = null
  constructor(private readonly expired: () => void) {}

  snapshot = async (signal: AbortSignal) => {
    try {
      const snapshot = await request<Snapshot>('/v1/admin/console', { signal, messages })
      if (!signal.aborted) {
        this.csrf = snapshot.csrf
        this.username = snapshot.username
      }
      return { ...snapshot, receivedAt: Date.now(), nodePages: 1 }
    } catch (error) {
      if (error instanceof RequestError && error.code === 'administrator_session') return null
      throw error
    }
  }
  async signIn(username: string, password: string, token: string | null) {
    const canonical = normalizeUsername(username)
    if (!canonical) throw new MessageError(message(networkCopy, 'invalidValues'))
    if (token) {
      if (!isValidNewPassword(password)) throw new MessageError(message(networkCopy, 'invalidValues'))
    } else if (!isValidLoginPassword(password)) {
      throw new MessageError(message(networkCopy, 'invalidCredentials'))
    }
    const password_verifier = await derivePasswordVerifier('admin', canonical, password)
    return request('/v1/admin/' + (token ? 'initialize' : 'login'), {
      data: token ? { username: canonical, password_verifier, token } : { username: canonical, password_verifier },
      messages,
    })
  }
  private async read<T>(route: string, signal: AbortSignal) {
    try {
      return await request<T>('/v1/admin/' + route, { signal, messages })
    } catch (error) {
      if (!signal.aborted && error instanceof RequestError && error.code === 'administrator_session') this.expired()
      throw error
    }
  }
  fleet = (signal: AbortSignal) =>
    this.read<NodePage & Overview>('nodes', signal)
  quota = (signal: AbortSignal) => this.read<Quota>('quota', signal)
  history = (range: HistoryRange, node: string | undefined, signal: AbortSignal) =>
    this.read<HistoryReport>('history?range=' + range + (node ? '&node=' + encodeURIComponent(node) : ''), signal)
  compareNodes = (range: HistoryRange, start: number, signal: AbortSignal) =>
    this.read<Comparison>('history?range=' + range + '&start=' + start, signal)
  nodes = (after: string, signal: AbortSignal) =>
    this.read<NodePage & FleetObservation>('nodes?after=' + encodeURIComponent(after), signal)
  community = (signal: AbortSignal) =>
    this.read<CommunitySnapshot>('community', signal)
  node = async (id: string, signal: AbortSignal): Promise<NodeReading> => {
    try {
      const { observation, ...value } = await this.read<NodeSnapshot & FleetObservation>('nodes/' + encodeURIComponent(id), signal)
      return { value, observation, receivedAt: Date.now() }
    } catch (error) {
      if (error instanceof RequestError && error.status === 404 && error.code === 'node_not_found') {
        const { observation } = error.fault
        if (typeof observation === 'number' && Number.isSafeInteger(observation) && observation > 0) {
          return { value: null, observation, receivedAt: Date.now() }
        }
      }
      throw error
    }
  }

  blocksSince = (version: number, signal: AbortSignal) =>
    this.read<Blocks | null>('blocks?version=' + version, signal)
  accounts = (signal: AbortSignal, after?: string) =>
    this.read<AccountPage>(after === undefined ? 'accounts' : 'accounts?after=' + encodeURIComponent(after), signal)
  lookupAccount = async (query: string, signal: AbortSignal) => {
    try {
      return await this.read<AccountSummary>('accounts/lookup?q=' + encodeURIComponent(query), signal)
    } catch (error) {
      if (error instanceof RequestError && error.code === 'account_not_found') return null
      throw error
    }
  }
  account = async (id: number[], signal: AbortSignal) => {
    try {
      return await this.read<AccountDetails>('accounts/' + encode(id), signal)
    } catch (error) {
      if (error instanceof RequestError && error.code === 'account_not_found') return null
      throw error
    }
  }

  private async write<T>(route: string, data: unknown, options: WriteOptions = {}) {
    try {
      return await request<T>('/v1/admin/' + route, {
        ...options, data, messages: options.messages ? { ...messages, ...options.messages } : messages,
        headers: { 'X-CSRF-Token': this.csrf },
      })
    } catch (error) {
      if (error instanceof RequestError && error.code === 'administrator_session') this.expired()
      throw error
    }
  }
  async signOut(): Promise<'signed_out' | 'session_changed'> {
    try {
      await this.write('logout', {})
      return 'signed_out'
    } catch (error) {
      if (error instanceof RequestError && error.code === 'csrf') return 'session_changed'
      throw error
    }
  }
  changePassword = async (currentPassword: string, newPassword: string) => {
    const username = this.username
    if (!username) throw new MessageError(message(networkCopy, 'sessionChanged'))
    if (!isValidNewPassword(newPassword)) throw new MessageError(message(networkCopy, 'invalidValues'))
    if (!isValidLoginPassword(currentPassword)) throw new MessageError(message(networkCopy, 'invalidCurrentPassword'))
    const [current_password_verifier, new_password_verifier] = await Promise.all([
      derivePasswordVerifier('admin', username, currentPassword),
      derivePasswordVerifier('admin', username, newPassword),
    ])
    const result = await this.write<{ csrf: string }>('password', {
      current_password_verifier,
      new_password_verifier,
    }, { messages: { credentials: message(networkCopy, 'invalidCurrentPassword') } })
    this.csrf = result.csrf
  }
  private async nodeCommand<T extends NodeCommit>(route: string, data: unknown, options: WriteOptions = {}): Promise<NodeReceipt<T>> {
    const value = await this.write<T & FleetObservation>(route, data, options)
    return { value, observation: value.observation, receivedAt: Date.now() }
  }
  discover = (url: string) => this.write<Discovery>('nodes/discover', { url })
  manage = (node: NodeDetails, action: FleetAction) => this.nodeCommand<NodeCommit>('nodes/manage', {
    node_key: node.spec.node_key, expected_state: node.state, expected_policy_version: node.policy_version, action,
  })
  enroll = (node: Enrollment) => this.nodeCommand<NodeSnapshot>('nodes', node)
  policy = (key: number[], change: PolicyChange) => this.nodeCommand<NodeSnapshot>('nodes/policy', { key, change }, { method: 'PUT' })
  async testPublicMail(email: string) {
    try {
      const delivery = await this.write<{ address: string; challenge: { id: string } }>(
        'public-mail', { email }, {
          timeoutMs: PUBLIC_MAIL_SEND_TIMEOUT_MS,
          messages: { rate_limited: publicMailRateLimit },
        },
      )
      const id = delivery?.challenge?.id
      if (typeof delivery?.address === 'string' && delivery.address && typeof id === 'string' && id) return delivery
    } catch (error) {
      if (error instanceof RequestError && (error.code === 'administrator_session' || Object.hasOwn(messages, error.code))) {
        throw error
      }
    }
    // A lost reply can follow a successful send. Only the returned challenge can verify that email.
    throw new MessageError(message(networkCopy, 'mailUnconfirmed'))
  }
  confirmPublicMail = (email: string, challenge: string, code: string) =>
    this.write<PolicySnapshot>('public-mail/verify', { email, challenge, code })
  updateSettings = (changes: SettingsChanges) => this.write<PolicySnapshot>('settings', changes, { method: 'PATCH' })
  dismissReview = (count: number) => this.write<MilestoneReview[]>('reviews/dismiss', { count })
  setBlock = (target: Target, blocked: boolean) => this.write<Blocks>('blocks', { ...target, blocked })
}
