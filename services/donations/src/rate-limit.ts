import { firstRow, type SqlStoragePort } from './sqlite'

const CLEANUP_BATCH_SIZE = 32
const RATE_LIMIT_STALE_SECONDS = 3600

export const RATE_LIMIT_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS rate_limits (
    bucket_key TEXT PRIMARY KEY,
    tokens REAL NOT NULL,
    updated_at INTEGER NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS idx_rate_limits_updated_at
    ON rate_limits (updated_at)`,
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
  clientIp: string,
  nowSec: number,
): RateLimitDecision {
  const policy = RATE_LIMIT_POLICIES[scope]
  const ipKey = `${scope}:ip:${clientIp}`
  const globalKey = policy.global === undefined ? null : `${scope}:global`

  const ipRow = firstRow(sql.exec(
    'SELECT tokens, updated_at FROM rate_limits WHERE bucket_key = ?',
    ipKey,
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

  const retryAfterSeconds = Math.max(
    ipEval.retryAfterSeconds,
    globalEval?.retryAfterSeconds ?? 0,
  )
  if (retryAfterSeconds > 0) {
    return { allowed: false, retryAfterSeconds }
  }

  // Defer stale-bucket eviction until after admission so 429 rejections remain read-only.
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
  return { allowed: true, retryAfterSeconds: 0 }
}
