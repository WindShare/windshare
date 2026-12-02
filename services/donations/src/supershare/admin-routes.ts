import { readAdminJsonBody, verifyAdminMutationGuards } from '../admin/guards'
import type { DonationsEnv } from '../env'
import { adminJsonResponse, getSuperShareCodesStub } from '../http'
import { parseOptionalBoundedText } from '../sanitize'
import {
  MAX_CODES,
  MAX_NOTE_LENGTH,
  MAX_USES,
  type BatchCursor,
  type BatchInput,
  type RevokeTarget,
} from './model'

const ROOT = '/v1/admin/supershare'
const UUID = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/
const MAX_EXPIRY = Date.UTC(9999, 11, 31, 23, 59, 59) / 1000
const CODE_LIST = /^\/v1\/admin\/supershare\/batches\/([^/]+)\/codes$/

function bounded(value: unknown, max: number): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1 && value <= max
}

function batchInput(data: Record<string, unknown>, now: number): BatchInput | null {
  if (Object.keys(data).some(key => !['plan', 'count', 'max_uses', 'expires_at', 'note'].includes(key)))
    return null
  const { plan, count, max_uses = 1, expires_at = null, note = null } = data
  if (plan !== 'month' && plan !== 'long_term') return null
  if (!bounded(count, MAX_CODES) || !bounded(max_uses, MAX_USES)) return null
  if (expires_at !== null && !(bounded(expires_at, MAX_EXPIRY) && expires_at > now)) return null
  const parsedNote = parseOptionalBoundedText(note, MAX_NOTE_LENGTH)
  if (!parsedNote.ok) return null
  return { plan, count, max_uses, expires_at, note: parsedNote.value }
}

function target(data: Record<string, unknown>): RevokeTarget | null {
  if (Object.keys(data).length !== 1) return null
  if (typeof data.batch_id === 'string' && UUID.test(data.batch_id)) return { batch_id: data.batch_id }
  if (typeof data.code_id === 'string' && UUID.test(data.code_id)) return { code_id: data.code_id }
  return null
}

function batchCursor(raw: string): BatchCursor | null {
  const parts = raw.split(':')
  const [seconds, id] = parts
  if (parts.length !== 2 || !seconds || !/^\d+$/.test(seconds) || !id || !UUID.test(id)) return null
  const created_at = Number(seconds)
  return Number.isSafeInteger(created_at) ? { created_at, id } : null
}

// Validate read cursors as positive safe integers without bounding by MAX_CODES so
// lowering the write limit never breaks pagination of larger historical batches.
function codeCursor(raw: string): number | null {
  if (!/^[1-9]\d*$/.test(raw)) return null
  const seq = Number(raw)
  return Number.isSafeInteger(seq) ? seq : null
}

async function list(env: DonationsEnv, url: URL): Promise<Response> {
  const after = url.searchParams.get('after')
  const stub = getSuperShareCodesStub(env)
  if (url.pathname === ROOT + '/batches') {
    const cursor = after === null ? null : batchCursor(after)
    if (after !== null && cursor === null) return adminJsonResponse({ error: 'invalid_cursor' }, 400)
    return adminJsonResponse(await stub.listCodeBatches(cursor))
  }
  const id = CODE_LIST.exec(url.pathname)?.[1]
  if (!id || !UUID.test(id)) return adminJsonResponse({ error: 'not_found' }, 404)
  const cursor = after === null ? null : codeCursor(after)
  if (after !== null && cursor === null) return adminJsonResponse({ error: 'invalid_cursor' }, 400)
  const result = await stub.listBatchCodes(id, cursor)
  return result ? adminJsonResponse(result) : adminJsonResponse({ error: 'not_found' }, 404)
}

export async function handleSuperShareAdmin(
  request: Request,
  env: DonationsEnv,
  url: URL,
  csrf: string,
  nowSec: () => number,
): Promise<Response> {
  if (request.method === 'GET') return list(env, url)
  if (request.method !== 'POST') return adminJsonResponse({ error: 'not_found' }, 404)
  const denied = verifyAdminMutationGuards(request, env, csrf)
  if (denied) return denied
  const body = await readAdminJsonBody(request)
  if (!body.ok) return body.response
  const stub = getSuperShareCodesStub(env)
  if (url.pathname === ROOT + '/codes') {
    const now = nowSec()
    const input = batchInput(body.data, now)
    return input
      ? adminJsonResponse(await stub.createCodes(input, now), 201)
      : adminJsonResponse({ error: 'invalid_batch' }, 400)
  }
  if (url.pathname === ROOT + '/revoke') {
    const selected = target(body.data)
    if (!selected) return adminJsonResponse({ error: 'invalid_target' }, 400)
    // Keep duplicate revocations idempotent (200) so retries and stale tabs converge cleanly.
    return (await stub.revokeCodes(selected)) === 'not_found'
      ? adminJsonResponse({ error: 'not_found' }, 404)
      : adminJsonResponse({ ok: true })
  }
  return adminJsonResponse({ error: 'not_found' }, 404)
}
