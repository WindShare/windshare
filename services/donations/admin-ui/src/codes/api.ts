import type {
  BatchInput,
  CodeBatch,
  CodePage,
  CodePreview,
  CreatedCodes,
  RevokeTarget,
} from '../../../src/model'
import type { ApiResult } from '../api'

type Validate<T> = (value: unknown) => value is T
type Request = <T>(
  path: string,
  validate: Validate<T>,
  options: { method?: 'POST'; body?: unknown; signal: AbortSignal },
) => Promise<ApiResult<T> | null>
const ROOT = '/v1/admin/supershare'

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isCount(value: unknown): boolean {
  return Number.isSafeInteger(value) && Number(value) >= 0
}
function nullableCount(value: unknown): boolean {
  return value === null || isCount(value)
}
function nullableString(value: unknown): boolean {
  return value === null || typeof value === 'string'
}

function isBatch(value: unknown): value is CodeBatch {
  return (
    record(value) &&
    typeof value.id === 'string' &&
    (value.plan === 'month' || value.plan === 'long_term') &&
    ['created_at', 'code_count', 'max_uses', 'total_used_count'].every(k => isCount(value[k])) &&
    nullableCount(value.expires_at) &&
    nullableString(value.note) &&
    typeof value.revoked === 'boolean'
  )
}

function isPreview(value: unknown): value is CodePreview {
  return (
    record(value) &&
    typeof value.id === 'string' &&
    typeof value.preview === 'string' &&
    isCount(value.seq) &&
    isCount(value.used_count) &&
    nullableCount(value.last_redeemed_at) &&
    typeof value.revoked === 'boolean'
  )
}

function codePage<T>(valid: Validate<T>): Validate<CodePage<T>> {
  return (v): v is CodePage<T> =>
    record(v) && Array.isArray(v.items) && v.items.every(valid) && nullableString(v.nextCursor)
}

function created(v: unknown): v is CreatedCodes {
  return (
    record(v) &&
    isBatch(v.batch) &&
    Array.isArray(v.codes) &&
    v.codes.length === v.batch.code_count &&
    v.codes.every(
      code => typeof code === 'string' && /^WS-(?:[0-9A-HJKMNP-TV-Z]{4}-){3}[0-9A-HJKMNP-TV-Z]{4}$/.test(code),
    )
  )
}

function cursor(after: string | null): string {
  return after === null ? '' : '?after=' + encodeURIComponent(after)
}

export function codeApi(request: Request) {
  return {
    batches: (after: string | null, signal: AbortSignal) =>
      request(ROOT + '/batches' + cursor(after), codePage(isBatch), { signal }),
    codes: (id: string, after: string | null, signal: AbortSignal) =>
      request(ROOT + '/batches/' + encodeURIComponent(id) + '/codes' + cursor(after), codePage(isPreview), {
        signal,
      }),
    generate: (input: BatchInput, signal: AbortSignal) =>
      request(ROOT + '/codes', created, { method: 'POST', body: input, signal }),
    revoke: (target: RevokeTarget, signal: AbortSignal) =>
      request(ROOT + '/revoke', (v): v is { ok: true } => record(v) && v.ok === true, {
        method: 'POST',
        body: target,
        signal,
      }),
  }
}
export type CodeApi = ReturnType<typeof codeApi>
