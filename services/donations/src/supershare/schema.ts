export const SUPERSHARE_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS supershare_batches (
    id TEXT PRIMARY KEY, plan TEXT NOT NULL CHECK(plan IN ('month','long_term')),
    code_count INTEGER NOT NULL, max_uses INTEGER NOT NULL, total_used_count INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER, revoked INTEGER NOT NULL DEFAULT 0, note TEXT, created_at INTEGER NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS supershare_batch_order ON supershare_batches(created_at DESC, id DESC)`,
  `CREATE TABLE IF NOT EXISTS supershare_codes (
    id TEXT PRIMARY KEY, batch_id TEXT NOT NULL REFERENCES supershare_batches(id),
    seq INTEGER NOT NULL, code_hash TEXT NOT NULL UNIQUE, preview TEXT NOT NULL,
    used_count INTEGER NOT NULL DEFAULT 0, revoked INTEGER NOT NULL DEFAULT 0, last_redeemed_at INTEGER,
    UNIQUE(batch_id, seq)
  )`,
  `CREATE TABLE IF NOT EXISTS supershare_redemptions (
    code_id TEXT NOT NULL REFERENCES supershare_codes(id), idempotency_key TEXT NOT NULL,
    plan TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(code_id, idempotency_key)
  )`,
  `CREATE INDEX IF NOT EXISTS supershare_redemption_age ON supershare_redemptions(created_at)`,
]
