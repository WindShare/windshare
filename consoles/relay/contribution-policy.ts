import type { ContributionPolicy, ContributionPolicyChanges, ContributionSettings } from './api'

export const GIB = 1024 ** 3
export const BYTES_PER_MEGABIT = 125_000

// Floor to whole display units so valid inputs scale into JS safe integers (and
// fit the relay's i64/u64 bounds) without awkward repeating decimals in browser
// range messages.
export const MAX_DAILY_GIB = Math.floor(Number.MAX_SAFE_INTEGER / GIB)
export const MAX_RATE_MBPS = Math.floor(Number.MAX_SAFE_INTEGER / BYTES_PER_MEGABIT)
export const MIN_CONNECTIONS = 2
export const MAX_CONNECTIONS = Number.MAX_SAFE_INTEGER
const DISPLAY_FRACTION_DIGITS = 2
const MIN_DISPLAYED_LIMIT = 10 ** -DISPLAY_FRACTION_DIGITS

export function publicConnectionSplit(
  draft: string,
  { defaults, ceiling, capacity }: Pick<ContributionSettings, 'defaults' | 'ceiling' | 'capacity'>,
): { maxSenders: number; reservedReceivers: number } | null {
  const parsed = parseOptionalScaledLimit(draft, 1, MIN_CONNECTIONS, MAX_CONNECTIONS)
  if (!parsed.ok) return null
  const effective = Math.min(parsed.value ?? defaults.connections, ceiling.connections ?? MAX_CONNECTIONS)
  const reserve = Math.ceil(effective / capacity.receiver_reserve_divisor)
  return {
    maxSenders: Math.min(effective - reserve, capacity.senders),
    reservedReceivers: Math.min(reserve, capacity.receivers),
  }
}

export function formatLimit(
  raw: number,
  unit: number,
  unitLabel: string | undefined,
  locale: string,
): string {
  const scaled = raw / unit
  let formatted: string
  if (unit === 1) {
    formatted = scaled.toLocaleString(locale, { maximumFractionDigits: 0 })
  } else if (scaled > 0 && scaled < MIN_DISPLAYED_LIMIT) {
    // Keep small positive limits distinguishable from an explicit zero budget.
    const floor = MIN_DISPLAYED_LIMIT.toLocaleString(locale, {
      minimumFractionDigits: DISPLAY_FRACTION_DIGITS,
      maximumFractionDigits: DISPLAY_FRACTION_DIGITS,
    })
    formatted = `< ${floor}`
  } else {
    formatted = scaled.toLocaleString(locale, { maximumFractionDigits: DISPLAY_FRACTION_DIGITS })
  }
  return unitLabel ? `${formatted} ${unitLabel}` : formatted
}

export interface ContributionLimitDraft {
  daily_bytes: string
  bytes_per_second: string
  connections: string
  host_uplink: string
}

export type ContributionLimitKey = keyof ContributionLimitDraft
export type ContributionLimitEdits = Partial<ContributionLimitDraft>

export function draftFromPolicy(policy: ContributionPolicy): ContributionLimitDraft {
  return {
    daily_bytes: policy.daily_bytes === null ? '' : String(policy.daily_bytes / GIB),
    bytes_per_second: policy.bytes_per_second === null ? '' : String(policy.bytes_per_second / BYTES_PER_MEGABIT),
    connections: policy.connections === null ? '' : String(policy.connections),
    host_uplink: policy.host_uplink === null ? '' : String(policy.host_uplink / BYTES_PER_MEGABIT),
  }
}

function parseScaledLimit(raw: string, unit: number, min: number, maxDisplay: number): number | null {
  const trimmed = raw.trim()
  if (!trimmed) return null
  const value = Number(trimmed)
  if (!Number.isFinite(value) || value < 0 || value > maxDisplay) return null
  if (unit === 1 && !Number.isInteger(value)) return null
  const scaled = Math.round(value * unit)
  if (!Number.isSafeInteger(scaled) || scaled < min) return null
  return scaled === 0 ? 0 : scaled
}

function parseOptionalScaledLimit(
  raw: string,
  unit: number,
  min: number,
  maxDisplay: number,
): { ok: true; value: number | null } | { ok: false } {
  const trimmed = raw.trim()
  if (!trimmed) return { ok: true, value: null }
  const parsed = parseScaledLimit(trimmed, unit, min, maxDisplay)
  return parsed === null ? { ok: false } : { ok: true, value: parsed }
}

export function parseContributionChanges(edits: ContributionLimitEdits): ContributionPolicyChanges | null {
  const changes: ContributionPolicyChanges = {}
  if (edits.daily_bytes !== undefined) {
    const daily = parseOptionalScaledLimit(edits.daily_bytes, GIB, 0, MAX_DAILY_GIB)
    if (!daily.ok) return null
    changes.daily_bytes = daily.value
  }
  if (edits.bytes_per_second !== undefined) {
    const rate = parseOptionalScaledLimit(edits.bytes_per_second, BYTES_PER_MEGABIT, 1, MAX_RATE_MBPS)
    if (!rate.ok) return null
    changes.bytes_per_second = rate.value
  }
  if (edits.connections !== undefined) {
    const connections = parseOptionalScaledLimit(edits.connections, 1, MIN_CONNECTIONS, MAX_CONNECTIONS)
    if (!connections.ok) return null
    changes.connections = connections.value
  }
  if (edits.host_uplink !== undefined) {
    const hostUplink = parseOptionalScaledLimit(edits.host_uplink, BYTES_PER_MEGABIT, 1, MAX_RATE_MBPS)
    if (!hostUplink.ok) return null
    changes.host_uplink = hostUplink.value
  }
  return changes
}
