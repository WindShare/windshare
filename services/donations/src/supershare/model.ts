export const MAX_CODES = 100
export const MAX_USES = 100_000
export const MAX_NOTE_LENGTH = 200

export type SuperSharePlan = 'month' | 'long_term'

export interface BatchInput {
  plan: SuperSharePlan
  count: number
  max_uses: number
  expires_at: number | null
  note: string | null
}

export interface CodeBatch extends Omit<BatchInput, 'count'> {
  id: string
  code_count: number
  total_used_count: number
  revoked: boolean
  created_at: number
}

export interface CodePreview {
  id: string
  seq: number
  preview: string
  used_count: number
  revoked: boolean
  last_redeemed_at: number | null
}

export interface CodePage<T> {
  items: T[]
  nextCursor: string | null
}

export interface BatchCursor {
  created_at: number
  id: string
}

export type RevokeTarget = { batch_id: string } | { code_id: string }
export type RevokeResult = 'revoked' | 'already_revoked' | 'not_found'
export interface CreatedCodes {
  batch: CodeBatch
  codes: string[]
}

export interface RedeemInput {
  codeHash: string
  sourceBucket: string
  idempotencyKey: string | null
  now: number
}

export type RedeemResult =
  | { status: 'redeemed'; plan: SuperSharePlan }
  | { status: 'invalid' }
  | { status: 'rate_limited'; retryAfterSeconds: number }

export interface SuperShareRpc {
  createCodes(input: BatchInput, now: number): CreatedCodes
  listCodeBatches(after: BatchCursor | null): CodePage<CodeBatch>
  listBatchCodes(batchId: string, after: number | null): CodePage<CodePreview> | null
  revokeCodes(target: RevokeTarget): RevokeResult
  redeemCode(input: RedeemInput): RedeemResult
}
