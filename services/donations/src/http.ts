import { ADMIN_CSP } from './admin/assets'
import {
  normalizeHttpOrigin,
  type DonationWallRpc,
  type DonationsEnv,
  type SuperShareCodesRpc,
} from './env'

export const MAX_CRYPTO_INTENT_BODY_BYTES = 8 * 1024
export const MAX_WEBHOOK_BODY_BYTES = 64 * 1024
export const MAX_ADMIN_BODY_BYTES = 8 * 1024
export const DONATION_WALL_INSTANCE_NAME = 'global'
export const SUPERSHARE_CODES_INSTANCE_NAME = 'global'
// __Host- binds the admin session cookie to this host (Secure, Path=/, no Domain)
// so sibling *.windshare.cc origins cannot shadow it via a Domain=.windshare.cc cookie.
export const ADMIN_COOKIE_NAME = '__Host-windshare_donate_admin'

export function getDonationWallStub(env: DonationsEnv): DurableObjectStub<DonationWallRpc> {
  return env.DONATION_WALL.get(env.DONATION_WALL.idFromName(DONATION_WALL_INSTANCE_NAME))
}

export function getSuperShareCodesStub(env: DonationsEnv): DurableObjectStub<SuperShareCodesRpc> {
  return env.SUPERSHARE_CODES.get(env.SUPERSHARE_CODES.idFromName(SUPERSHARE_CODES_INSTANCE_NAME))
}

export type BodyReadResult =
  | { readonly ok: true; readonly text: string }
  | { readonly ok: false; readonly reason: 'body_too_large' }

export function jsonResponse(
  body: unknown,
  status = 200,
  extraHeaders?: Record<string, string>,
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      'Content-Type': 'application/json; charset=utf-8',
      'X-Content-Type-Options': 'nosniff',
      ...extraHeaders,
    },
  })
}

export function adminSecurityHeaders(contentType: string): Record<string, string> {
  return {
    'Content-Type': contentType,
    'Cache-Control': 'no-store',
    'Content-Security-Policy': ADMIN_CSP,
    'Referrer-Policy': 'no-referrer',
    'X-Content-Type-Options': 'nosniff',
  }
}

export function adminJsonResponse(
  body: unknown,
  status = 200,
  extraHeaders?: Record<string, string>,
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      ...adminSecurityHeaders('application/json; charset=utf-8'),
      ...extraHeaders,
    },
  })
}

const TOKEN_CHAR = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]$/

function isOws(code: number): boolean {
  return code === 0x20 || code === 0x09
}

function isQuotedChar(code: number): boolean {
  return code === 0x09 || (code >= 0x20 && code <= 0x7e) || (code >= 0x80 && code <= 0xff)
}

function skipOws(input: string, index: number): number {
  let cursor = index
  while (cursor < input.length && isOws(input.charCodeAt(cursor))) cursor += 1
  return cursor
}

function trimOws(input: string): string {
  const start = skipOws(input, 0)
  let end = input.length
  while (end > start && isOws(input.charCodeAt(end - 1))) end -= 1
  return input.slice(start, end)
}

function equalsAsciiIgnoreCase(left: string, right: string): boolean {
  if (left.length !== right.length) return false
  for (let i = 0; i < left.length; i += 1) {
    let a = left.charCodeAt(i)
    let b = right.charCodeAt(i)
    if (a >= 0x41 && a <= 0x5a) a += 0x20
    if (b >= 0x41 && b <= 0x5a) b += 0x20
    if (a !== b) return false
  }
  return true
}

function scanToken(input: string, start: number): number {
  let cursor = start
  while (cursor < input.length && TOKEN_CHAR.test(input[cursor] ?? '')) cursor += 1
  return cursor > start ? cursor : -1
}

function scanQuotedString(input: string, start: number): number {
  let cursor = start + 1
  while (cursor < input.length) {
    const code = input.charCodeAt(cursor)
    cursor += 1
    if (code === 0x22) return cursor
    const literal = code === 0x5c ? input.charCodeAt(cursor++) : code
    if (Number.isNaN(literal) || !isQuotedChar(literal)) return -1
  }
  return -1
}

function scanParameter(input: string, start: number): number {
  const nameEnd = scanToken(input, start)
  if (nameEnd === -1 || input.charCodeAt(nameEnd) !== 0x3d) return -1
  const valueStart = nameEnd + 1
  if (input.charCodeAt(valueStart) === 0x22) return scanQuotedString(input, valueStart)
  return scanToken(input, valueStart)
}

export function hasMediaType(request: Request, expectedMime: string): boolean {
  const raw = request.headers.get('Content-Type')
  if (raw === null) return false
  const semi = raw.indexOf(';')
  const media = trimOws(semi === -1 ? raw : raw.slice(0, semi))
  if (!equalsAsciiIgnoreCase(media, expectedMime)) return false
  if (semi === -1) return true

  // RFC 9110 §5.6.6 allows empty parameter slots after a semicolon, but rejects
  // folded duplicate Content-Type values (", ...") and malformed parameters.
  let cursor = semi
  while (cursor < raw.length) {
    if (raw.charCodeAt(cursor) !== 0x3b) return false
    cursor = skipOws(raw, cursor + 1)
    if (cursor >= raw.length || raw.charCodeAt(cursor) === 0x3b) continue
    cursor = scanParameter(raw, cursor)
    if (cursor === -1) return false
    cursor = skipOws(raw, cursor)
  }
  return true
}

export async function readBoundedText(
  request: Request,
  maxBytes: number,
): Promise<BodyReadResult> {
  const declaredLength = request.headers.get('Content-Length')
  if (declaredLength !== null) {
    const parsedLength = Number(declaredLength)
    if (Number.isFinite(parsedLength) && parsedLength > maxBytes) {
      return { ok: false, reason: 'body_too_large' }
    }
  }

  if (request.body === null) {
    return { ok: true, text: '' }
  }

  const reader = request.body.getReader()
  const chunks: Uint8Array[] = []
  let totalBytes = 0

  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      totalBytes += value.byteLength
      if (totalBytes > maxBytes) {
        await reader.cancel()
        return { ok: false, reason: 'body_too_large' }
      }
      chunks.push(value)
    }
  } finally {
    reader.releaseLock()
  }

  const combined = new Uint8Array(totalBytes)
  let offset = 0
  for (const chunk of chunks) {
    combined.set(chunk, offset)
    offset += chunk.byteLength
  }
  return { ok: true, text: new TextDecoder().decode(combined) }
}

export function parseCookie(header: string | null, name: string): string | null {
  if (header === null || header.length === 0) return null
  for (const part of header.split(';')) {
    const eqIndex = part.indexOf('=')
    if (eqIndex <= 0) continue
    const key = part.slice(0, eqIndex).trim()
    if (key === name) {
      const value = part.slice(eqIndex + 1).trim()
      return value.length > 0 ? value : null
    }
  }
  return null
}

export function isSameOriginRequest(
  request: Request,
  expectedOrigin: string,
  publicOrigin?: string | null,
): boolean {
  const origin = request.headers.get('Origin')?.trim()
  if (origin === undefined || origin.length === 0) return false
  const normalizedExpected = normalizeHttpOrigin(expectedOrigin)
  if (normalizedExpected !== null && origin === normalizedExpected) return true
  const normalizedPublic = normalizeHttpOrigin(publicOrigin)
  return normalizedPublic !== null && origin === normalizedPublic
}

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function parseJsonObject(text: string): Record<string, unknown> | null {
  try {
    const parsed: unknown = JSON.parse(text)
    return isPlainObject(parsed) ? parsed : null
  } catch {
    return null
  }
}
