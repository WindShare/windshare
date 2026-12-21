import { randomBytes } from 'node:crypto'
import {
  ADMIN_SESSION_TTL_SECONDS,
  CRYPTO_INTENT_TTL_SECONDS,
  applyVisibilityCommand,
  clampDonatedAt,
  defaultDonationConfig,
  encodeAdminCursor,
  type AdminConfigPatch,
  type AdminDonationsCursor,
  type AdminDonationsFilter,
  type AdminDonationsPage,
  type AdminSessionRecord,
  type AdminVisibilityCommand,
  type AdminVisibilityCounts,
  type CommitDonationInput,
  type CommitDonationResult,
  type CreateAdminSessionInput,
  type CreateCryptoIntentInput,
  type CreateManualDonationInput,
  type CreateManualDonationResult,
  type CryptoCheckoutIntent,
  type DonationConfig,
  type DonationProvider,
  type DonationRecord,
  type NonPrivateVisibilityKind,
  type PublicWallEntry,
  type WallVisibility,
} from './model'
import { firstRow, type SqlStoragePort } from './sqlite'
import { consumeRateLimitInTx, type LimitedBy, type RateLimitDecision, type RateLimitScope } from './rate-limit'
import { determineInitialVisibility } from './wall/visibility'
import {
  PublicWallProjectionStore,
  commitResultToPublicWallDelta,
  computePublicWallEtag,
  matchesIfNoneMatch,
  recordBatchPublicWallDelta,
  singleAddedPublicWallDelta,
  visibilityTransitionToPublicWallDelta,
  type WallSnapshot,
} from './wall-projection'
import {
  ADMIN_DONATION_COLUMNS,
  INSERT_DONATION_SQL,
  INSERT_MANUAL_IDEMPOTENCY_SQL,
  REDACT_PRIVATE_DONATION_SQL,
  SELECT_MANUAL_IDEMPOTENCY_SQL,
  WALL_SCHEMA_STATEMENTS,
  buildAdminDonationsQuery,
  computeManualDonationRequestHash,
  normalizeAdminPageLimit,
  reduceVisibilityCounts,
  rowToCryptoIntent,
  rowToDonationRecord,
} from './wall-queries'

export { computePublicWallEtag, matchesIfNoneMatch, type SqlStoragePort, type WallSnapshot }

const CLEANUP_BATCH_SIZE = 32
// Keep parameterized IN-clause chunks well under SQLite's 999 bound parameter ceiling.
const SQL_IN_BATCH_SIZE = 100

export interface WallStoreOptions {
  readonly projectionFingerprint?: string
}

export type CreateIntentResult =
  | { readonly ok: true; readonly intent: CryptoCheckoutIntent }
  | { readonly ok: false; readonly code: 'crypto_checkout_paused' }
  | { readonly ok: false; readonly code: 'rate_limited'; readonly retryAfterSeconds: number; readonly limitedBy: LimitedBy }

export type ModerateVisibilityResult =
  | {
    readonly ok: true
    readonly record: DonationRecord
    readonly fromVisibility: WallVisibility
    readonly toVisibility: WallVisibility
    readonly counts: AdminVisibilityCounts
  }
  | { readonly ok: false; readonly code: 'not_found' | 'private_donor_immutable' | 'invalid_transition' }

function generateUrlSafeId(byteLength: number): string {
  return randomBytes(byteLength).toString('base64url')
}

export class WallStore {
  private readonly sql: SqlStoragePort
  private readonly runTx: <T>(closure: () => T) => T
  private readonly wallProjection: PublicWallProjectionStore

  constructor(
    sql: SqlStoragePort,
    runTx: <T>(closure: () => T) => T = fn => fn(),
    options?: WallStoreOptions,
  ) {
    this.sql = sql
    this.runTx = runTx
    this.wallProjection = new PublicWallProjectionStore(
      sql,
      runTx,
      options?.projectionFingerprint,
    )
    this.ensureSchema()
  }

  private ensureSchema(): void {
    this.runTx(() => {
      for (const statement of WALL_SCHEMA_STATEMENTS) {
        this.sql.exec(statement)
      }
      // Pending invoices can settle after a deployment. Keep them and review their
      // stored text at settlement if no earlier decision was recorded.
      const reasonColumn = firstRow(this.sql.exec(
        "SELECT name FROM pragma_table_info('crypto_intents') WHERE name = 'review_reason'",
      ))
      if (!reasonColumn) this.sql.exec('ALTER TABLE crypto_intents ADD COLUMN review_reason TEXT')
      const defaults = defaultDonationConfig()
      this.sql.exec(
        `INSERT OR IGNORE INTO donation_config (
          singleton_id,
          min_public_cny_minor,
          min_public_usd_minor,
          moderation_enabled,
          crypto_checkout_paused,
          wall_version
        ) VALUES (1, ?, ?, ?, ?, 0)`,
        defaults.minPublicCnyMinor,
        defaults.minPublicUsdMinor,
        Number(defaults.requireManualReview),
        Number(defaults.cryptoCheckoutPaused),
      )
      this.wallProjection.seedEmptyProjectionInTx()
    })
  }

  private readConfigRow(): { readonly config: DonationConfig; readonly wallVersion: number } {
    const row = firstRow(this.sql.exec(
      `SELECT min_public_cny_minor, min_public_usd_minor, moderation_enabled,
              crypto_checkout_paused, wall_version
       FROM donation_config WHERE singleton_id = 1`,
    ))
    if (row === null) {
      throw new Error('donation_config singleton row is missing')
    }
    return {
      config: {
        minPublicCnyMinor: Number(row.min_public_cny_minor),
        minPublicUsdMinor: Number(row.min_public_usd_minor),
        requireManualReview: Number(row.moderation_enabled) === 1,
        cryptoCheckoutPaused: Number(row.crypto_checkout_paused) === 1,
      },
      wallVersion: Number(row.wall_version),
    }
  }

  getConfig(): DonationConfig {
    return this.readConfigRow().config
  }

  patchConfig(patch: AdminConfigPatch): DonationConfig {
    return this.runTx(() => {
      const { config } = this.readConfigRow()
      const next: DonationConfig = {
        minPublicCnyMinor: patch.minPublicCnyMinor ?? config.minPublicCnyMinor,
        minPublicUsdMinor: patch.minPublicUsdMinor ?? config.minPublicUsdMinor,
        requireManualReview: patch.requireManualReview ?? config.requireManualReview,
        cryptoCheckoutPaused: patch.cryptoCheckoutPaused ?? config.cryptoCheckoutPaused,
      }
      // Config governs future intake and checkout admission only; it is not projected into the public wall.
      this.sql.exec(
        `UPDATE donation_config
         SET min_public_cny_minor = ?,
             min_public_usd_minor = ?,
             moderation_enabled = ?,
             crypto_checkout_paused = ?
         WHERE singleton_id = 1`,
        next.minPublicCnyMinor,
        next.minPublicUsdMinor,
        next.requireManualReview ? 1 : 0,
        next.cryptoCheckoutPaused ? 1 : 0,
      )
      return next
    })
  }

  getPublicWallSnapshot(): WallSnapshot {
    return this.wallProjection.getSnapshot()
  }

  consumeRateLimit(scope: RateLimitScope, source: string, nowSec: number): RateLimitDecision {
    const decision = this.runTx(() => consumeRateLimitInTx(this.sql, scope, source, nowSec))
    return { allowed: decision.allowed, retryAfterSeconds: decision.retryAfterSeconds }
  }

  createCryptoIntent(input: CreateCryptoIntentInput): CreateIntentResult {
    return this.runTx(() => {
      const { config } = this.readConfigRow()
      if (config.cryptoCheckoutPaused) {
        return { ok: false, code: 'crypto_checkout_paused' }
      }
      const rateLimit = consumeRateLimitInTx(this.sql, 'crypto', input.source, input.nowSec)
      if (!rateLimit.allowed) {
        return {
          ok: false, code: 'rate_limited',
          limitedBy: rateLimit.limitedBy, retryAfterSeconds: rateLimit.retryAfterSeconds,
        }
      }

      // Lazily evict a bounded batch of expired intents to avoid unbounded storage growth.
      this.sql.exec(
        `DELETE FROM crypto_intents WHERE intent_id IN (
          SELECT intent_id FROM crypto_intents WHERE expires_at <= ? LIMIT ?
        )`,
        input.nowSec,
        CLEANUP_BATCH_SIZE,
      )

      const intent: CryptoCheckoutIntent = {
        intentId: generateUrlSafeId(16),
        displayName: input.submission.displayName,
        message: input.submission.message,
        reviewReason: input.submission.reviewReason,
        requestedUsdMinor: input.requestedUsdMinor,
        returnOrigin: input.returnOrigin,
        createdAt: input.nowSec,
        expiresAt: input.nowSec + CRYPTO_INTENT_TTL_SECONDS,
      }
      this.sql.exec(
        `INSERT INTO crypto_intents (
          intent_id, display_name, message, review_reason, requested_usd_minor,
          return_origin, created_at, expires_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
        intent.intentId,
        intent.displayName,
        intent.message,
        intent.reviewReason,
        intent.requestedUsdMinor,
        intent.returnOrigin,
        intent.createdAt,
        intent.expiresAt,
      )
      return { ok: true, intent }
    })
  }

  getCryptoIntent(intentId: string, nowSec: number): CryptoCheckoutIntent | null {
    const row = firstRow(this.sql.exec(
      `SELECT intent_id, display_name, message, review_reason, requested_usd_minor,
              return_origin, created_at, expires_at
       FROM crypto_intents
       WHERE intent_id = ? AND expires_at > ?`,
      intentId,
      nowSec,
    ))
    return row === null ? null : rowToCryptoIntent(row)
  }

  hasDonation(provider: DonationProvider, externalId: string): boolean {
    const row = firstRow(this.sql.exec(
      'SELECT 1 AS found FROM donations WHERE provider = ? AND external_id = ? LIMIT 1',
      provider,
      externalId,
    ))
    return row !== null
  }

  findExistingExternalIds(
    provider: DonationProvider,
    externalIds: readonly string[],
  ): string[] {
    const uniqueIds = [...new Set(externalIds.filter(id => id.length > 0))]
    if (uniqueIds.length === 0) return []
    const existing: string[] = []
    for (let offset = 0; offset < uniqueIds.length; offset += SQL_IN_BATCH_SIZE) {
      const chunk = uniqueIds.slice(offset, offset + SQL_IN_BATCH_SIZE)
      const placeholders = chunk.map(() => '?').join(', ')
      const rows = this.sql.exec(
        `SELECT external_id FROM donations WHERE provider = ? AND external_id IN (${placeholders})`,
        provider,
        ...chunk,
      )
      for (const row of rows) {
        existing.push(String(row.external_id))
      }
    }
    return existing
  }

  private insertDonationRecord(record: DonationRecord, nowSec: number): void {
    this.sql.exec(
      INSERT_DONATION_SQL,
      record.id,
      record.provider,
      record.externalId,
      record.displayName,
      record.amountMinor,
      record.currency,
      record.minorDigits,
      record.message,
      record.visibility.kind,
      JSON.stringify(record.visibility),
      record.donatedAt,
      nowSec,
    )
  }

  private redactExistingDonationAsPrivateInTx(
    existing: DonationRecord,
    previousVisibility: NonPrivateVisibilityKind,
  ): CommitDonationResult {
    const privateVisibility: WallVisibility = { kind: 'private_donor' }
    this.sql.exec(
      REDACT_PRIVATE_DONATION_SQL,
      privateVisibility.kind,
      JSON.stringify(privateVisibility),
      existing.id,
    )
    return {
      outcome: 'redacted_private',
      record: {
        ...existing,
        displayName: null,
        message: null,
        visibility: privateVisibility,
      },
      previousVisibility,
    }
  }

  private insertDonationInTx(
    input: CommitDonationInput,
    config: DonationConfig,
    nowSec: number,
  ): CommitDonationResult {
    const existing = firstRow(this.sql.exec(
      `SELECT ${ADMIN_DONATION_COLUMNS}
       FROM donations
       WHERE provider = ? AND external_id = ?
       LIMIT 1`,
      input.provider,
      input.externalId,
    ))
    if (existing !== null) {
      const existingRecord = rowToDonationRecord(existing)
      // Authoritative provider privacy overrides any pre-existing non-private record
      // (e.g. a manual entry published before a delayed private Ko-fi webhook arrived).
      if (input.submission.kind === 'private' && existingRecord.visibility.kind !== 'private_donor') {
        return this.redactExistingDonationAsPrivateInTx(existingRecord, existingRecord.visibility.kind)
      }
      return { outcome: 'deduplicated', record: existingRecord }
    }

    const text = input.submission.kind === 'public' ? input.submission : null
    const visibility = determineInitialVisibility({
      amountMinor: input.amountMinor,
      currency: input.currency,
      submission: input.submission,
      config,
    })
    const donatedAt = clampDonatedAt(input.donatedAt, nowSec)
    const record: DonationRecord = {
      id: generateUrlSafeId(12),
      provider: input.provider,
      externalId: input.externalId,
      displayName: text?.displayName ?? null,
      amountMinor: input.amountMinor,
      currency: input.currency,
      minorDigits: input.minorDigits,
      message: text?.message ?? null,
      visibility,
      donatedAt,
    }

    this.insertDonationRecord(record, nowSec)
    return { outcome: 'inserted', record }
  }

  private resolveManualIdempotencyInTx(
    idempotencyKey: string,
    requestHash: string,
  ): CreateManualDonationResult | null {
    const entry = firstRow(this.sql.exec(SELECT_MANUAL_IDEMPOTENCY_SQL, idempotencyKey))
    if (entry === null) return null

    const existingDonationId = String(entry.donation_id)
    if (String(entry.request_hash) !== requestHash) {
      return { ok: false, code: 'idempotency_key_conflict', existingDonationId }
    }
    const existing = firstRow(this.sql.exec(
      `SELECT ${ADMIN_DONATION_COLUMNS} FROM donations WHERE id = ?`,
      existingDonationId,
    ))
    if (existing === null) {
      throw new Error(`manual_donation_idempotency references missing donation ${existingDonationId}`)
    }
    return {
      ok: true,
      record: rowToDonationRecord(existing),
      counts: this.getVisibilityCounts(),
      replayed: true,
    }
  }

  createManualDonation(
    input: CreateManualDonationInput,
    nowSec: number,
  ): CreateManualDonationResult {
    return this.wallProjection.runProjectedTx<CreateManualDonationResult>(() => {
      const requestHash = input.idempotencyKey === null
        ? null
        : computeManualDonationRequestHash(input)
      if (input.idempotencyKey !== null && requestHash !== null) {
        const replayed = this.resolveManualIdempotencyInTx(input.idempotencyKey, requestHash)
        if (replayed !== null) return { result: replayed, delta: null }
      }

      const externalId = input.externalId ?? `manual_${generateUrlSafeId(12)}`
      if (this.hasDonation(input.provider, externalId)) {
        return { result: { ok: false, code: 'duplicate_external_id' }, delta: null }
      }
      const record: DonationRecord = {
        id: generateUrlSafeId(12),
        provider: input.provider,
        externalId,
        displayName: input.displayName,
        amountMinor: input.amountMinor,
        currency: input.currency,
        minorDigits: input.minorDigits,
        message: input.message,
        visibility: { kind: 'published' },
        donatedAt: clampDonatedAt(input.donatedAt, nowSec),
      }
      this.insertDonationRecord(record, nowSec)
      if (input.idempotencyKey !== null && requestHash !== null) {
        this.sql.exec(INSERT_MANUAL_IDEMPOTENCY_SQL, input.idempotencyKey, requestHash, record.id, nowSec)
      }
      return {
        result: {
          ok: true,
          record,
          counts: this.getVisibilityCounts(),
          replayed: false,
        },
        delta: singleAddedPublicWallDelta(record),
      }
    })
  }

  commitDonation(input: CommitDonationInput, nowSec: number): CommitDonationResult {
    return this.wallProjection.runProjectedTx(() => {
      const { config } = this.readConfigRow()
      const result = this.insertDonationInTx(input, config, nowSec)
      return { result, delta: commitResultToPublicWallDelta(result) }
    })
  }

  commitDonationsBatch(
    inputs: readonly CommitDonationInput[],
    nowSec: number,
  ): CommitDonationResult[] {
    if (inputs.length === 0) return []
    return this.wallProjection.runProjectedTx(() => {
      const { config } = this.readConfigRow()
      const results: CommitDonationResult[] = []
      const addedById = new Map<string, PublicWallEntry>()
      const removedIds = new Set<string>()
      for (const input of inputs) {
        const result = this.insertDonationInTx(input, config, nowSec)
        recordBatchPublicWallDelta(result, addedById, removedIds)
        results.push(result)
      }
      const delta = addedById.size === 0 && removedIds.size === 0
        ? null
        : { added: [...addedById.values()], removedIds }
      return { result: results, delta }
    })
  }

  createAdminSession(input: CreateAdminSessionInput): AdminSessionRecord {
    return this.runTx(() => {
      this.sql.exec(
        `DELETE FROM admin_sessions WHERE session_hash IN (
          SELECT session_hash FROM admin_sessions WHERE expires_at <= ? LIMIT ?
        )`,
        input.nowSec,
        CLEANUP_BATCH_SIZE,
      )
      const expiresAt = input.nowSec + ADMIN_SESSION_TTL_SECONDS
      this.sql.exec(
        `INSERT INTO admin_sessions (session_hash, csrf_token, created_at, expires_at)
         VALUES (?, ?, ?, ?)`,
        input.sessionHash,
        input.csrfToken,
        input.nowSec,
        expiresAt,
      )
      return { csrfToken: input.csrfToken, expiresAt }
    })
  }

  verifyAdminSession(sessionHash: string, nowSec: number): AdminSessionRecord | null {
    const row = firstRow(this.sql.exec(
      `SELECT csrf_token, expires_at
       FROM admin_sessions
       WHERE session_hash = ? AND expires_at > ?`,
      sessionHash,
      nowSec,
    ))
    if (row === null) return null
    return {
      csrfToken: String(row.csrf_token),
      expiresAt: Number(row.expires_at),
    }
  }

  revokeAdminSession(sessionHash: string): void {
    this.sql.exec('DELETE FROM admin_sessions WHERE session_hash = ?', sessionHash)
  }

  getVisibilityCounts(): AdminVisibilityCounts {
    return reduceVisibilityCounts(
      this.sql.exec(
        'SELECT visibility_kind, COUNT(*) AS count FROM donations GROUP BY visibility_kind',
      ),
    )
  }

  listAdminDonations(
    afterCursor: AdminDonationsCursor | null,
    rawLimit?: number | null,
    filter?: AdminDonationsFilter,
  ): AdminDonationsPage {
    const limit = normalizeAdminPageLimit(rawLimit)
    const built = buildAdminDonationsQuery(afterCursor, limit, filter)
    const rows = this.sql.exec(built.sql, ...built.bindings)

    const items: DonationRecord[] = []
    let nextCursor: string | null = null
    for (const row of rows) {
      if (built.matchesRow !== null && !built.matchesRow(row)) continue
      const lastOnPage = items[limit - 1]
      if (lastOnPage !== undefined) {
        nextCursor = encodeAdminCursor(lastOnPage)
        break
      }
      items.push(rowToDonationRecord(row))
    }

    return {
      items,
      nextCursor,
      config: this.getConfig(),
      counts: this.getVisibilityCounts(),
    }
  }

  moderateDonationVisibility(
    id: string,
    command: AdminVisibilityCommand,
    nowSec: number,
  ): ModerateVisibilityResult {
    return this.wallProjection.runProjectedTx<ModerateVisibilityResult>(() => {
      const row = firstRow(this.sql.exec(
        `SELECT id, provider, external_id, display_name, amount_minor, currency,
                minor_digits, message, visibility_kind, visibility_json, donated_at
         FROM donations WHERE id = ?`,
        id,
      ))
      if (row === null) {
        return { result: { ok: false, code: 'not_found' }, delta: null }
      }
      const existing = rowToDonationRecord(row)
      const transition = applyVisibilityCommand(existing.visibility, command, nowSec)
      if (!transition.ok) {
        return { result: transition, delta: null }
      }

      this.sql.exec(
        `UPDATE donations
         SET visibility_kind = ?, visibility_json = ?
         WHERE id = ?`,
        transition.next.kind,
        JSON.stringify(transition.next),
        id,
      )
      const updatedRecord: DonationRecord = { ...existing, visibility: transition.next }
      return {
        result: {
          ok: true,
          record: updatedRecord,
          fromVisibility: existing.visibility,
          toVisibility: transition.next,
          counts: this.getVisibilityCounts(),
        },
        delta: visibilityTransitionToPublicWallDelta(
          existing.visibility.kind,
          transition.next.kind,
          updatedRecord,
        ),
      }
    })
  }
}
