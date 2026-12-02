export const IDEMPOTENCY_KEY_HEADER = 'Idempotency-Key'
const IDEMPOTENCY_KEY_PATTERN = /^[A-Za-z0-9._:-]+$/

export const MAX_IDEMPOTENCY_KEY_LENGTH = 128

export function parseOptionalIdempotencyKey(
  raw: string | null,
): { readonly ok: true; readonly value: string | null } | { readonly ok: false } {
  if (raw === null) return { ok: true, value: null }
  const trimmed = raw.trim()
  if (
    trimmed.length === 0 ||
    trimmed.length > MAX_IDEMPOTENCY_KEY_LENGTH ||
    !IDEMPOTENCY_KEY_PATTERN.test(trimmed)
  ) {
    return { ok: false }
  }
  return { ok: true, value: trimmed }
}
