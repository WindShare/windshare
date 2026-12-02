const PLAN_CHECK = "CHECK(plan IN ('month','long_term'))"

// Enforce structural domain invariants at the SQLite boundary without encoding
// configurable write limits (such as MAX_CODES or MAX_USES) into DDL.
export const SUPERSHARE_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS supershare_batches (
    id TEXT PRIMARY KEY,
    plan TEXT NOT NULL ${PLAN_CHECK},
    code_count INTEGER NOT NULL CHECK(code_count >= 1),
    max_uses INTEGER NOT NULL CHECK(max_uses >= 1),
    total_used_count INTEGER NOT NULL DEFAULT 0 CHECK(total_used_count >= 0),
    expires_at INTEGER CHECK(expires_at IS NULL OR expires_at > 0),
    revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN (0, 1)),
    note TEXT,
    created_at INTEGER NOT NULL CHECK(created_at >= 0)
  )`,
  `CREATE INDEX IF NOT EXISTS supershare_batch_order ON supershare_batches(created_at DESC, id DESC)`,
  `CREATE TABLE IF NOT EXISTS supershare_codes (
    id TEXT PRIMARY KEY,
    batch_id TEXT NOT NULL REFERENCES supershare_batches(id),
    seq INTEGER NOT NULL CHECK(seq >= 1),
    code_hash TEXT NOT NULL UNIQUE,
    preview TEXT NOT NULL,
    used_count INTEGER NOT NULL DEFAULT 0 CHECK(used_count >= 0),
    revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN (0, 1)),
    last_redeemed_at INTEGER CHECK(last_redeemed_at IS NULL OR last_redeemed_at >= 0),
    UNIQUE(batch_id, seq)
  )`,
  `CREATE TABLE IF NOT EXISTS supershare_redemptions (
    code_id TEXT NOT NULL REFERENCES supershare_codes(id),
    idempotency_key TEXT NOT NULL,
    plan TEXT NOT NULL ${PLAN_CHECK},
    created_at INTEGER NOT NULL CHECK(created_at >= 0),
    PRIMARY KEY(code_id, idempotency_key)
  )`,
  `CREATE INDEX IF NOT EXISTS supershare_redemption_age ON supershare_redemptions(created_at)`,
]
