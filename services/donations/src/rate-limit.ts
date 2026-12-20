import { createHmac, randomBytes } from 'node:crypto'
import { firstRow, type SqlStoragePort } from './sqlite'

const CLEANUP_BATCH_SIZE = 32
const RATE_LIMIT_STALE_SECONDS = 3600
const SECONDS_PER_DAY = 86_400
const RATE_LIMIT_KEY_BYTES = 32
const LOG_BUCKET_HEX_CHARS = 32
const SOURCE_BUCKET_HMAC_DOMAIN = 'windshare/donations-source-bucket/v1\0'
const SOURCE_LOG_HMAC_DOMAIN = 'windshare/donations-source-log/v1\0'

export const RATE_LIMIT_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS rate_limits (
    bucket_key TEXT PRIMARY KEY,
    tokens REAL NOT NULL,
    updated_at INTEGER NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS idx_rate_limits_updated_at
    ON rate_limits (updated_at)`,
  // Each DO rotates its own random daily HMAC key in place so rate-limit rows and
  // observability logs never hold raw IPs or invertible unkeyed IPv4 digests, while
  // requiring zero extra deployment secrets and gaining forward secrecy after rollover.
  `CREATE TABLE IF NOT EXISTS rate_limit_key (
    singleton_id INTEGER PRIMARY KEY CHECK (singleton_id = 1),
    day_epoch INTEGER NOT NULL,
    secret_hex TEXT NOT NULL
  )`,
]

export type RateLimitScope = 'crypto' | 'admin_login' | 'supershare'

interface BucketPolicy {
  readonly capacity: number
  readonly windowSeconds: number
}

interface ScopeRateLimitPolicy {
  readonly ip: BucketPolicy
  readonly global?: BucketPolicy
}

const RATE_LIMIT_POLICIES: Readonly<Record<RateLimitScope, ScopeRateLimitPolicy>> = Object.freeze({
  crypto: {
    // Bound unauthenticated NOWPayments invoice creation and 7-day intent storage
    // while leaving headroom for legitimate retries and shared-NAT donors.
    ip: { capacity: 5, windowSeconds: 60 },
    global: { capacity: 30, windowSeconds: 60 },
  },
  supershare: {
    // Public releases may bring many independent redeemers at the same moment.
    ip: { capacity: 12, windowSeconds: 60 },
    global: { capacity: 3000, windowSeconds: 60 },
  },
  admin_login: {
    // Omit a shared global bucket so unauthenticated callers cannot lock out the operator;
    // distributed guessing is bounded by requiring a high-entropy DONATE_ADMIN_PASSWORD.
    ip: { capacity: 5, windowSeconds: 300 },
  },
})

export interface RateLimitDecision {
  readonly allowed: boolean
  readonly retryAfterSeconds: number
}

export type LimitedBy = 'source' | 'global' | 'both'

export type ConsumedRateLimit =
  | { allowed: true; retryAfterSeconds: 0; sourceBucket: string }
  | { allowed: false; retryAfterSeconds: number; sourceBucket: string | null; limitedBy: LimitedBy }

function limitedBy(sourceWait: number, globalWait: number): LimitedBy {
  if (sourceWait === 0) return 'global'
  return globalWait === 0 ? 'source' : 'both'
}

function hmacSource(secretHex: string, domain: string, source: string): string {
  return createHmac('sha256', Buffer.from(secretHex, 'hex'))
    .update(domain, 'utf8')
    .update(source, 'utf8')
    .digest('hex')
}

function sourceLogTag(secretHex: string, source: string): string {
  return hmacSource(secretHex, SOURCE_LOG_HMAC_DOMAIN, source).slice(0, LOG_BUCKET_HEX_CHARS)
}

function readActiveDailyKey(sql: SqlStoragePort, currentDay: number): string | null {
  const row = firstRow(sql.exec(
    'SELECT day_epoch, secret_hex FROM rate_limit_key WHERE singleton_id = 1',
  ))
  if (row === null) return null
  // Keep the stored key across tiny backwards clock skew so active buckets never flap.
  return Number(row.day_epoch) >= currentDay ? String(row.secret_hex) : null
}

function persistDailyKey(sql: SqlStoragePort, currentDay: number, secretHex: string): void {
  sql.exec(
    `INSERT INTO rate_limit_key (singleton_id, day_epoch, secret_hex)
     VALUES (1, ?, ?)
     ON CONFLICT(singleton_id) DO UPDATE SET day_epoch = excluded.day_epoch, secret_hex = excluded.secret_hex`,
    currentDay,
    secretHex,
  )
}

function evaluateBucket(
  row: Record<string, unknown> | null,
  policy: BucketPolicy,
  nowSec: number,
): { readonly available: number; readonly retryAfterSeconds: number } {
  const refillPerSec = policy.capacity / policy.windowSeconds
  let available = policy.capacity
  if (row !== null) {
    const prevTokens = Number(row.tokens)
    const prevUpdated = Number(row.updated_at)
    const elapsed = Math.max(0, nowSec - prevUpdated)
    available = Math.min(policy.capacity, prevTokens + elapsed * refillPerSec)
  }
  if (available >= 1) {
    return { available, retryAfterSeconds: 0 }
  }
  const deficit = 1 - available
  return {
    available,
    retryAfterSeconds: Math.max(1, Math.ceil(deficit / refillPerSec)),
  }
}

export function consumeRateLimitInTx(
  sql: SqlStoragePort,
  scope: RateLimitScope,
  source: string,
  nowSec: number,
): ConsumedRateLimit {
  const policy = RATE_LIMIT_POLICIES[scope]
  const currentDay = Math.floor(nowSec / SECONDS_PER_DAY)
  const existingKey = readActiveDailyKey(sql, currentDay)
  const existingIpKey = existingKey === null
    ? null
    : `${scope}:ip:${hmacSource(existingKey, SOURCE_BUCKET_HMAC_DOMAIN, source)}`
  const globalKey = policy.global === undefined ? null : `${scope}:global`

  const ipRow = existingIpKey === null
    ? null
    : firstRow(sql.exec(
      'SELECT tokens, updated_at FROM rate_limits WHERE bucket_key = ?',
      existingIpKey,
    ))
  const ipEval = evaluateBucket(ipRow, policy.ip, nowSec)

  const globalEval = policy.global !== undefined && globalKey !== null
    ? evaluateBucket(
      firstRow(sql.exec(
        'SELECT tokens, updated_at FROM rate_limits WHERE bucket_key = ?',
        globalKey,
      )),
      policy.global,
      nowSec,
    )
    : null

  const globalWait = globalEval?.retryAfterSeconds ?? 0
  const retryAfterSeconds = Math.max(ipEval.retryAfterSeconds, globalWait)
  if (retryAfterSeconds > 0) {
    return {
      allowed: false,
      limitedBy: limitedBy(ipEval.retryAfterSeconds, globalWait),
      retryAfterSeconds,
      sourceBucket: existingKey === null ? null : sourceLogTag(existingKey, source),
    }
  }

  // Defer key rotation and stale-bucket eviction until after admission so 429
  // rejections stay strictly read-only even across UTC day rollover.
  let activeKey = existingKey
  let ipKey = existingIpKey
  if (activeKey === null || ipKey === null) {
    activeKey = randomBytes(RATE_LIMIT_KEY_BYTES).toString('hex')
    persistDailyKey(sql, currentDay, activeKey)
    ipKey = `${scope}:ip:${hmacSource(activeKey, SOURCE_BUCKET_HMAC_DOMAIN, source)}`
  }

  sql.exec(
    `DELETE FROM rate_limits WHERE bucket_key IN (
      SELECT bucket_key FROM rate_limits WHERE updated_at <= ? LIMIT ?
    )`,
    nowSec - RATE_LIMIT_STALE_SECONDS,
    CLEANUP_BATCH_SIZE,
  )

  const upsertSql = `INSERT INTO rate_limits (bucket_key, tokens, updated_at)
    VALUES (?, ?, ?)
    ON CONFLICT(bucket_key) DO UPDATE SET tokens = excluded.tokens, updated_at = excluded.updated_at`
  sql.exec(upsertSql, ipKey, ipEval.available - 1, nowSec)
  if (globalKey !== null && globalEval !== null) {
    sql.exec(upsertSql, globalKey, globalEval.available - 1, nowSec)
  }
  return {
    allowed: true,
    retryAfterSeconds: 0,
    sourceBucket: sourceLogTag(activeKey, source),
  }
}
