import { RATE_LIMIT_SCHEMA } from './rate-limit'
import { createHash } from 'node:crypto'
import {
  emptyVisibilityCounts,
  type AdminDonationsCursor,
  type AdminDonationsFilter,
  type AdminVisibilityCounts,
  type CreateManualDonationInput,
  type CryptoCheckoutIntent,
  type DonationProvider,
  type DonationRecord,
  type PublicWallEntry,
  type VisibilityKind,
  type WallVisibility,
} from './model'
import type { RankableSupporterEntry } from './wall/ranking'
import { JOIN_CONTROLS, stripJoinControls } from './wall/text'

const DEFAULT_ADMIN_PAGE_LIMIT = 50
const MAX_ADMIN_PAGE_LIMIT = 100

interface AdminDonationsQuery {
  readonly sql: string
  readonly bindings: readonly unknown[]
  readonly matchesRow: ((row: Record<string, unknown>) => boolean) | null
}

export const WALL_SCHEMA_STATEMENTS: readonly string[] = [
  `CREATE TABLE IF NOT EXISTS donations (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    external_id TEXT NOT NULL,
    display_name TEXT,
    amount_minor INTEGER NOT NULL,
    currency TEXT NOT NULL,
    minor_digits INTEGER NOT NULL,
    message TEXT,
    visibility_kind TEXT NOT NULL,
    visibility_json TEXT NOT NULL,
    donated_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    UNIQUE(provider, external_id)
  )`,
  `CREATE INDEX IF NOT EXISTS idx_donations_public_wall
    ON donations (visibility_kind, donated_at DESC, id DESC)`,
  `CREATE INDEX IF NOT EXISTS idx_donations_admin_cursor
    ON donations (donated_at DESC, id DESC)`,
  `CREATE TABLE IF NOT EXISTS crypto_intents (
    intent_id TEXT PRIMARY KEY,
    display_name TEXT,
    message TEXT,
    review_reason TEXT,
    requested_usd_minor INTEGER NOT NULL,
    return_origin TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS idx_crypto_intents_expires_at
    ON crypto_intents (expires_at)`,
  `CREATE TABLE IF NOT EXISTS admin_sessions (
    session_hash TEXT PRIMARY KEY,
    csrf_token TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS idx_admin_sessions_expires_at
    ON admin_sessions (expires_at)`,
  ...RATE_LIMIT_SCHEMA,
  `CREATE TABLE IF NOT EXISTS donation_config (
    singleton_id INTEGER PRIMARY KEY CHECK (singleton_id = 1),
    min_public_cny_minor INTEGER NOT NULL,
    min_public_usd_minor INTEGER NOT NULL,
    moderation_enabled INTEGER NOT NULL,
    crypto_checkout_paused INTEGER NOT NULL,
    wall_version INTEGER NOT NULL
  )`,
  `CREATE TABLE IF NOT EXISTS manual_donation_idempotency (
    idempotency_key TEXT PRIMARY KEY,
    request_hash TEXT NOT NULL,
    donation_id TEXT NOT NULL,
    created_at INTEGER NOT NULL
  )`,
  `CREATE TABLE IF NOT EXISTS public_wall_projection (
    singleton_id INTEGER PRIMARY KEY CHECK (singleton_id = 1),
    wall_version INTEGER NOT NULL,
    projection_fingerprint TEXT NOT NULL,
    top_supporters_json TEXT NOT NULL,
    snapshot_json TEXT NOT NULL,
    etag TEXT NOT NULL
  )`,
]

export const ADMIN_DONATION_COLUMNS = `id, provider, external_id, display_name, amount_minor, currency,
  minor_digits, message, visibility_kind, visibility_json, donated_at`

export const PUBLIC_WALL_ENTRY_COLUMNS = `id, provider, display_name, amount_minor, currency,
  minor_digits, message, donated_at`

export const PUBLIC_WALL_RECENT_SQL = `SELECT ${PUBLIC_WALL_ENTRY_COLUMNS}
FROM donations
WHERE visibility_kind = 'published'
ORDER BY donated_at DESC, id DESC
LIMIT ?`

// Omit message/provider and ORDER BY during rare fallback ranking rebuilds so SQLite
// streams only the fields required to select the winning Top Supporters IDs.
export const PUBLIC_WALL_RANKABLE_SQL = `SELECT id, display_name, amount_minor, currency, minor_digits, donated_at
FROM donations
WHERE visibility_kind = 'published'`

export const SELECT_PUBLIC_WALL_PROJECTION_SQL = `SELECT c.wall_version AS current_wall_version,
       p.wall_version AS projected_wall_version,
       p.projection_fingerprint,
       p.top_supporters_json,
       p.snapshot_json,
       p.etag
FROM donation_config c
LEFT JOIN public_wall_projection p ON p.singleton_id = 1
WHERE c.singleton_id = 1`

export const UPSERT_PUBLIC_WALL_PROJECTION_SQL = `INSERT INTO public_wall_projection (
  singleton_id,
  wall_version,
  projection_fingerprint,
  top_supporters_json,
  snapshot_json,
  etag
) VALUES (1, ?, ?, ?, ?, ?)
ON CONFLICT(singleton_id) DO UPDATE SET
  wall_version = excluded.wall_version,
  projection_fingerprint = excluded.projection_fingerprint,
  top_supporters_json = excluded.top_supporters_json,
  snapshot_json = excluded.snapshot_json,
  etag = excluded.etag`

// Seed the initial empty projection only for brand-new databases at version 0 with zero
// published rows so upgraded databases with existing donations still trigger self-healing.
export const SEED_EMPTY_PUBLIC_WALL_PROJECTION_SQL = `INSERT OR IGNORE INTO public_wall_projection (
  singleton_id,
  wall_version,
  projection_fingerprint,
  top_supporters_json,
  snapshot_json,
  etag
)
SELECT 1, 0, ?, '[]', ?, ?
FROM donation_config
WHERE singleton_id = 1
  AND wall_version = 0
  AND NOT EXISTS (SELECT 1 FROM donations WHERE visibility_kind = 'published' LIMIT 1)`

export const INSERT_DONATION_SQL = `INSERT INTO donations (
  id, provider, external_id, display_name, amount_minor, currency,
  minor_digits, message, visibility_kind, visibility_json, donated_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

export const REDACT_PRIVATE_DONATION_SQL = `UPDATE donations
SET display_name = NULL,
    message = NULL,
    visibility_kind = ?,
    visibility_json = ?
WHERE id = ?`

export const SELECT_MANUAL_IDEMPOTENCY_SQL = `SELECT request_hash, donation_id
FROM manual_donation_idempotency
WHERE idempotency_key = ?`

export const INSERT_MANUAL_IDEMPOTENCY_SQL = `INSERT INTO manual_donation_idempotency (
  idempotency_key, request_hash, donation_id, created_at
) VALUES (?, ?, ?, ?)`

export function rowToCryptoIntent(row: Record<string, unknown>): CryptoCheckoutIntent {
  const reviewReason = row.review_reason
  if (reviewReason !== null && reviewReason !== 'pii_detected' && reviewReason !== 'url_detected') {
    throw new Error('Invalid checkout review reason')
  }
  return {
    intentId: String(row.intent_id),
    displayName: row.display_name === null ? null : String(row.display_name),
    message: row.message === null ? null : String(row.message),
    reviewReason,
    requestedUsdMinor: Number(row.requested_usd_minor),
    returnOrigin: String(row.return_origin),
    createdAt: Number(row.created_at),
    expiresAt: Number(row.expires_at),
  }
}

export function normalizeAdminPageLimit(rawLimit?: number | null): number {
  // Guard SQLite's integer LIMIT invariant here so fractional, NaN, or unsafe-integer
  // inputs from any caller cannot trigger SQLITE_MISMATCH.
  const candidate = rawLimit !== null && rawLimit !== undefined && Number.isSafeInteger(rawLimit)
    ? rawLimit
    : DEFAULT_ADMIN_PAGE_LIMIT
  return Math.min(MAX_ADMIN_PAGE_LIMIT, Math.max(1, candidate))
}

export function rowToDonationRecord(row: Record<string, unknown>): DonationRecord {
  return {
    id: String(row.id),
    provider: String(row.provider) as DonationProvider,
    externalId: String(row.external_id),
    displayName: row.display_name === null ? null : String(row.display_name),
    amountMinor: Number(row.amount_minor),
    currency: String(row.currency),
    minorDigits: Number(row.minor_digits),
    message: row.message === null ? null : String(row.message),
    visibility: JSON.parse(String(row.visibility_json)) as WallVisibility,
    donatedAt: Number(row.donated_at),
  }
}

export function rowToPublicWallEntry(row: Record<string, unknown>): PublicWallEntry {
  return {
    id: String(row.id),
    provider: String(row.provider) as DonationProvider,
    displayName: row.display_name === null ? null : String(row.display_name),
    amountMinor: Number(row.amount_minor),
    currency: String(row.currency),
    minorDigits: Number(row.minor_digits),
    message: row.message === null ? null : String(row.message),
    donatedAt: Number(row.donated_at),
  }
}

export function rowToRankableSupporterEntry(row: Record<string, unknown>): RankableSupporterEntry {
  return {
    id: String(row.id),
    displayName: row.display_name === null ? null : String(row.display_name),
    amountMinor: Number(row.amount_minor),
    currency: String(row.currency),
    minorDigits: Number(row.minor_digits),
    donatedAt: Number(row.donated_at),
  }
}

const ADMIN_SEARCH_COLUMNS = ['display_name', 'message', 'external_id', 'id'] as const
const ADMIN_SEARCH_TEXT = JOIN_CONTROLS.reduce<string>(
  (sql, mark) => `REPLACE(${sql}, char(${mark.codePointAt(0)}), '')`,
  `CONCAT(${ADMIN_SEARCH_COLUMNS.join(', ')})`,
)

function compileAdminSearch(query?: string) {
  if (!query) return null
  const literal = stripJoinControls(query).trim()
  if (!literal) return null

  // Any match must contain every uncased run (e.g. order digits or Chinese text).
  // The longest one lets SQLite discard misses before rows cross into JavaScript.
  const requiredFragment = literal.match(/[^\p{Cased}\s]+/gu)?.sort((a, b) => b.length - a.length)[0]

  // SQLite LOWER is ASCII-only. Unicode simple case folding handles final sigma
  // even in substrings. Check each field separately so matches cannot span columns.
  const pattern = new RegExp(RegExp.escape(literal), 'iu')
  const matchesRow = (row: Record<string, unknown>) => ADMIN_SEARCH_COLUMNS.some(column => {
    const value = row[column]
    return typeof value === 'string' && pattern.test(stripJoinControls(value))
  })
  return { requiredFragment, matchesRow }
}

export function buildAdminDonationsQuery(
  cursor: AdminDonationsCursor | null,
  limit: number,
  filter?: AdminDonationsFilter,
): AdminDonationsQuery {
  const clauses: string[] = []
  const bindings: unknown[] = []

  if (filter?.visibility !== undefined) {
    clauses.push('visibility_kind = ?')
    bindings.push(filter.visibility)
  }
  if (filter?.provider !== undefined) {
    clauses.push('provider = ?')
    bindings.push(filter.provider)
  }
  if (cursor !== null) {
    clauses.push('((donated_at < ?) OR (donated_at = ? AND id < ?))')
    bindings.push(cursor.donatedAt, cursor.donatedAt, cursor.id)
  }

  const search = compileAdminSearch(filter?.query)
  if (search?.requiredFragment) {
    clauses.push(`INSTR(${ADMIN_SEARCH_TEXT}, ?) > 0`)
    bindings.push(search.requiredFragment)
  }

  const whereClause = clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}\n` : ''
  const sql = `SELECT ${ADMIN_DONATION_COLUMNS}
    FROM donations
    ${whereClause}ORDER BY donated_at DESC, id DESC`
  // With a text filter the page boundary depends on matches, not candidate rows.
  if (search) return { sql, bindings, matchesRow: search.matchesRow }
  bindings.push(limit + 1)
  return { sql: `${sql} LIMIT ?`, bindings, matchesRow: null }
}

export function reduceVisibilityCounts(
  rows: Iterable<Record<string, unknown>>,
): AdminVisibilityCounts {
  const counts: Record<VisibilityKind | 'total', number> = { ...emptyVisibilityCounts() }
  for (const row of rows) {
    const kind = String(row.visibility_kind)
    const count = Number(row.count)
    if (!Number.isFinite(count) || count <= 0) continue
    if (
      kind === 'published'
      || kind === 'pending_review'
      || kind === 'below_threshold'
      || kind === 'hidden'
      || kind === 'private_donor'
    ) {
      counts[kind] += count
      counts.total += count
    }
  }
  return counts
}

export function computeManualDonationRequestHash(input: CreateManualDonationInput): string {
  // Hash normalized caller-supplied fields before server defaults (generated externalId and
  // nowSec clamping) so identical retries replay across clock ticks while edited payloads conflict.
  const canonical = JSON.stringify([
    input.provider,
    input.externalId,
    input.displayName,
    input.amountMinor,
    input.currency,
    input.minorDigits,
    input.message,
    input.donatedAt,
  ])
  return createHash('sha256').update(canonical).digest('hex')
}
