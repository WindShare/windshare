import { randomUUID } from 'node:crypto'
import { emit } from '../log'
import { consumeRateLimitInTx, RATE_LIMIT_SCHEMA } from '../rate-limit'
import { firstRow, type SqlStoragePort, type Transaction } from '../sqlite'
import { displayCode, generateCode, hashCode } from './code'
import type {
  BatchCursor,
  BatchInput,
  CodeBatch,
  CodePage,
  CodePreview,
  CreatedCodes,
  RedeemInput,
  RedeemResult,
  RevokeResult,
  RevokeTarget,
  SuperSharePlan,
  SuperShareRpc,
} from './model'
import { SUPERSHARE_SCHEMA } from './schema'

const PAGE_SIZE = 25
const REPLAY_WINDOW_SECONDS = 24 * 60 * 60
const CLEANUP_BATCH = 32
const BATCH_COLUMNS = 'id, plan, code_count, max_uses, total_used_count, expires_at, revoked, note, created_at'
const PREVIEW_COLUMNS = 'id, seq, preview, used_count, revoked, last_redeemed_at'

type Row = Record<string, unknown>

function batch(row: Row): CodeBatch {
  return {
    id: String(row.id),
    plan: row.plan as SuperSharePlan,
    code_count: Number(row.code_count),
    max_uses: Number(row.max_uses),
    total_used_count: Number(row.total_used_count),
    expires_at: row.expires_at as number | null,
    revoked: Boolean(row.revoked),
    note: row.note as string | null,
    created_at: Number(row.created_at),
  }
}

function preview(row: Row): CodePreview {
  return {
    id: String(row.id),
    seq: Number(row.seq),
    preview: String(row.preview),
    used_count: Number(row.used_count),
    revoked: Boolean(row.revoked),
    last_redeemed_at: row.last_redeemed_at as number | null,
  }
}

function page<T>(rows: T[], cursor: (row: T) => string): CodePage<T> {
  const last = rows[PAGE_SIZE - 1]
  return {
    items: rows.slice(0, PAGE_SIZE),
    nextCursor: rows.length > PAGE_SIZE && last !== undefined ? cursor(last) : null,
  }
}

function revocationReason(row: Row): string | null {
  if (row.batch_revoked) return 'batch_revoked'
  if (row.revoked) return 'code_revoked'
  return null
}

function consumptionRejection(row: Row, now: number): string | null {
  if (row.expires_at !== null && Number(row.expires_at) <= now) return 'expired'
  return Number(row.used_count) >= Number(row.max_uses) ? 'exhausted' : null
}

type Decision =
  | { status: 'invalid'; reason: string; sourceBucket: string | null }
  | { status: 'rate_limited'; retryAfterSeconds: number; sourceBucket: string | null }
  | {
      status: 'redeemed'
      plan: SuperSharePlan
      batch_id: string
      code_id: string
      used_count: number
      max_uses: number
      idempotent_replay: boolean
    }

export class SuperShareStore implements SuperShareRpc {
  private readonly sql: SqlStoragePort
  private readonly tx: Transaction

  constructor(sql: SqlStoragePort, tx: Transaction) {
    this.sql = sql
    this.tx = tx
    tx(() => {
      for (const statement of [...RATE_LIMIT_SCHEMA, ...SUPERSHARE_SCHEMA]) sql.exec(statement)
    })
  }

  createCodes(input: BatchInput, now: number): CreatedCodes {
    const { count, ...settings } = input
    const value: CodeBatch = {
      ...settings,
      id: randomUUID(),
      created_at: now,
      code_count: count,
      total_used_count: 0,
      revoked: false,
    }
    const codes = this.tx(() => {
      this.sql.exec(
        `INSERT INTO supershare_batches (id, plan, code_count, max_uses, expires_at, note, created_at)
        VALUES (?, ?, ?, ?, ?, ?, ?)`,
        value.id,
        input.plan,
        count,
        input.max_uses,
        input.expires_at,
        input.note,
        now,
      )
      return Array.from({ length: count }, (_, index) => {
        const code = generateCode()
        this.sql.exec(
          `INSERT INTO supershare_codes (id, batch_id, seq, code_hash, preview) VALUES (?, ?, ?, ?, ?)`,
          randomUUID(),
          value.id,
          index + 1,
          hashCode(code),
          'WS-••••-' + code.slice(-4),
        )
        return displayCode(code)
      })
    })
    emit('info', 'supershare_codes_generated', {
      batch_id: value.id,
      plan: input.plan,
      count,
      max_uses: input.max_uses,
    })
    return { batch: value, codes }
  }

  listCodeBatches(after: BatchCursor | null): CodePage<CodeBatch> {
    const filter = after === null ? '' : 'WHERE (created_at, id) < (?, ?)'
    const params = after === null ? [] : [after.created_at, after.id]
    const rows = this.sql.exec(
      `SELECT ${BATCH_COLUMNS} FROM supershare_batches ${filter}
      ORDER BY created_at DESC, id DESC LIMIT ?`,
      ...params,
      PAGE_SIZE + 1,
    )
    return page(Array.from(rows, batch), b => b.created_at + ':' + b.id)
  }

  listBatchCodes(batchId: string, after: number | null): CodePage<CodePreview> | null {
    if (!firstRow(this.sql.exec('SELECT id FROM supershare_batches WHERE id = ?', batchId))) return null
    const filter = after === null ? '' : 'AND seq > ?'
    const params = after === null ? [batchId] : [batchId, after]
    const rows = this.sql.exec(
      `SELECT ${PREVIEW_COLUMNS} FROM supershare_codes WHERE batch_id = ? ${filter}
      ORDER BY seq LIMIT ?`,
      ...params,
      PAGE_SIZE + 1,
    )
    return page(Array.from(rows, preview), c => String(c.seq))
  }

  revokeCodes(target: RevokeTarget): RevokeResult {
    const isBatch = 'batch_id' in target
    const table = isBatch ? 'supershare_batches' : 'supershare_codes'
    const id = isBatch ? target.batch_id : target.code_id
    const outcome = this.tx((): RevokeResult => {
      const row = firstRow(this.sql.exec(`SELECT revoked FROM ${table} WHERE id = ?`, id))
      if (!row) return 'not_found'
      // Short-circuit duplicate revocations so retries stay read-only without emitting duplicate audit logs.
      if (Number(row.revoked) === 1) return 'already_revoked'
      this.sql.exec(`UPDATE ${table} SET revoked = 1 WHERE id = ?`, id)
      // Revocation immediately stops future /redeem responses; purge cached replay
      // rows now so revoked codes do not hold dead replay state for 24 hours.
      if (isBatch) {
        this.sql.exec(
          `DELETE FROM supershare_redemptions
          WHERE code_id IN (SELECT id FROM supershare_codes WHERE batch_id = ?)`,
          id,
        )
      } else {
        this.sql.exec('DELETE FROM supershare_redemptions WHERE code_id = ?', id)
      }
      return 'revoked'
    })
    if (outcome === 'revoked') emit('info', 'supershare_code_revoked', { target })
    return outcome
  }

  redeemCode(input: RedeemInput): RedeemResult {
    // Publish a receipt only after the transaction commits. Private rejection reasons stay here.
    const decision = this.tx(() => this.decide(input))
    if (decision.status === 'redeemed') {
      const { status, ...details } = decision
      emit('info', 'supershare_code_redeemed', details)
      return { status, plan: decision.plan }
    }
    const reason = decision.status === 'invalid' ? decision.reason : decision.status
    const fields: Record<string, unknown> = { reason }
    if (decision.sourceBucket !== null) fields.source_bucket = decision.sourceBucket
    emit('warn', 'supershare_code_rejected', fields)
    return decision.status === 'invalid'
      ? { status: 'invalid' }
      : { status: 'rate_limited', retryAfterSeconds: decision.retryAfterSeconds }
  }

  private decide(input: RedeemInput): Decision {
    const limit = consumeRateLimitInTx(this.sql, 'supershare', input.source, input.now)
    if (!limit.allowed) {
      return {
        status: 'rate_limited',
        retryAfterSeconds: limit.retryAfterSeconds,
        sourceBucket: limit.sourceBucket,
      }
    }
    const cutoff = input.now - REPLAY_WINDOW_SECONDS
    this.sql.exec(
      `DELETE FROM supershare_redemptions WHERE rowid IN
        (SELECT rowid FROM supershare_redemptions WHERE created_at <= ? LIMIT ?)`,
      cutoff,
      CLEANUP_BATCH,
    )
    const row = firstRow(
      this.sql.exec(
        `SELECT c.id, c.batch_id, c.used_count, c.revoked,
        b.revoked AS batch_revoked, b.plan, b.max_uses, b.expires_at FROM supershare_codes c
        JOIN supershare_batches b ON b.id = c.batch_id WHERE c.code_hash = ?`,
        input.codeHash,
      ),
    )
    if (!row) return { status: 'invalid', reason: 'unknown', sourceBucket: limit.sourceBucket }
    // Check revocation before idempotent replay so revoking a code or batch takes effect immediately.
    const revoked = revocationReason(row)
    if (revoked !== null) return { status: 'invalid', reason: revoked, sourceBucket: limit.sourceBucket }
    const replay =
      input.idempotencyKey === null
        ? null
        : firstRow(
            this.sql.exec(
              'SELECT plan FROM supershare_redemptions WHERE code_id = ? AND idempotency_key = ? AND created_at > ?',
              row.id,
              input.idempotencyKey,
              cutoff,
            ),
          )
    if (replay === null) {
      const reason = consumptionRejection(row, input.now)
      if (reason !== null) return { status: 'invalid', reason, sourceBucket: limit.sourceBucket }
      this.consume(row, input)
    }
    const plan = (replay?.plan ?? row.plan) as SuperSharePlan
    return {
      status: 'redeemed',
      plan,
      batch_id: String(row.batch_id),
      code_id: String(row.id),
      used_count: Number(row.used_count) + Number(replay === null),
      max_uses: Number(row.max_uses),
      idempotent_replay: replay !== null,
    }
  }

  private consume(row: Row, input: RedeemInput): void {
    this.sql.exec(
      'UPDATE supershare_codes SET used_count = used_count + 1, last_redeemed_at = ? WHERE id = ?',
      input.now,
      row.id,
    )
    this.sql.exec(
      'UPDATE supershare_batches SET total_used_count = total_used_count + 1 WHERE id = ?',
      row.batch_id,
    )
    if (input.idempotencyKey !== null) {
      // Lazy cleanup is bounded; the same expired key may still occupy its primary key.
      this.sql.exec(
        `INSERT INTO supershare_redemptions (code_id, idempotency_key, plan, created_at) VALUES (?, ?, ?, ?)
        ON CONFLICT(code_id, idempotency_key) DO UPDATE SET plan = excluded.plan, created_at = excluded.created_at`,
        row.id,
        input.idempotencyKey,
        row.plan,
        input.now,
      )
    }
  }
}
