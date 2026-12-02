import { DurableObject } from 'cloudflare:workers'
import type { DonationsEnv, SuperShareCodesRpc } from '../env'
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
} from './model'
import { SuperShareStore } from './store'

// Isolate unauthenticated redemption traffic in its own SQLite Durable Object so
// public code floods cannot contend with donation webhooks or admin sessions.
export class SuperShareCodes extends DurableObject<DonationsEnv> implements SuperShareCodesRpc {
  private readonly store: SuperShareStore

  constructor(ctx: DurableObjectState, env: DonationsEnv) {
    super(ctx, env)
    this.store = new SuperShareStore(
      this.ctx.storage.sql,
      fn => this.ctx.storage.transactionSync(fn),
    )
  }

  createCodes(input: BatchInput, now: number): CreatedCodes {
    return this.store.createCodes(input, now)
  }

  listCodeBatches(after: BatchCursor | null): CodePage<CodeBatch> {
    return this.store.listCodeBatches(after)
  }

  listBatchCodes(batchId: string, after: number | null): CodePage<CodePreview> | null {
    return this.store.listBatchCodes(batchId, after)
  }

  revokeCodes(target: RevokeTarget): RevokeResult {
    return this.store.revokeCodes(target)
  }

  redeemCode(input: RedeemInput): RedeemResult {
    return this.store.redeemCode(input)
  }
}
