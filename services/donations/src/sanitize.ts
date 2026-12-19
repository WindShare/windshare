import {
  KNOWN_CURRENCY_DECIMALS,
  MAX_CRYPTO_USD_MINOR,
  MIN_CRYPTO_USD_MINOR,
  isKnownCurrency,
} from './model'

const MAX_INFERRED_MINOR_DIGITS = 4
const ISO_CURRENCY_PATTERN = /^[A-Z]{3}$/
const DECIMAL_AMOUNT_PATTERN = /^(\d+)(?:\.(\d+))?$/
// Keep join controls for scripts and emoji while preventing overrides of visual reading order.
const DISPLAY_CONTROL_PATTERN = /[\p{Bidi_Control}\u00AD\u200B\u2060\uFEFF]/gu
const VISIBLE_CONTENT_PATTERN = /[^\s\p{Default_Ignorable_Code_Point}]/u
const COLLAPSIBLE_WHITESPACE_PATTERN = /[\r\n\t\u2028\u2029]+/g

export interface ParsedMoney {
  readonly amountMinor: number
  readonly currency: string
  readonly minorDigits: number
  readonly knownCurrency: boolean
}

function isDisallowedControlCode(codePoint: number): boolean {
  if (codePoint === 0x09 || codePoint === 0x0a || codePoint === 0x0d) return false
  return (codePoint >= 0x00 && codePoint <= 0x1f) || (codePoint >= 0x7f && codePoint <= 0x9f)
}

function stripControlChars(value: string): string {
  let result = ''
  for (const ch of value) {
    const codePoint = ch.codePointAt(0)
    if (codePoint !== undefined && !isDisallowedControlCode(codePoint)) {
      result += ch
    }
  }
  return result
}

export function sanitizePlainText(raw: string | null | undefined): string | null {
  if (raw === null || raw === undefined) return null
  const sanitized = stripControlChars(raw)
    .replace(DISPLAY_CONTROL_PATTERN, '')
    .replace(COLLAPSIBLE_WHITESPACE_PATTERN, ' ')
    .trim()
  return VISIBLE_CONTENT_PATTERN.test(sanitized) ? sanitized : null
}

// String slicing and Intl.Segmenter use UTF-16 offsets, but the field limits count code points.
function codePointPrefixEnd(text: string, maxCodePoints: number): number {
  if (text.length <= maxCodePoints) return text.length
  let offset = 0
  let count = 0
  for (const point of text) {
    if (count === maxCodePoints) break
    offset += point.length
    count += 1
  }
  return offset
}

function visiblePrefix(text: string, end: number): string | null {
  const prefix = text.slice(0, end).trimEnd()
  return VISIBLE_CONTENT_PATTERN.test(prefix) ? prefix : null
}

export function sanitizeAndTruncatePlainText(
  raw: string | null | undefined,
  maxCodePoints: number,
): string | null {
  const text = sanitizePlainText(raw)
  if (text === null) return null
  const end = codePointPrefixEnd(text, maxCodePoints)
  return end === text.length ? text : visiblePrefix(text, end)
}

let graphemes: Intl.Segmenter | undefined

export function truncateForDisplay(sanitized: string | null, maxCodePoints: number): string | null {
  if (sanitized === null) return null
  const end = codePointPrefixEnd(sanitized, maxCodePoints)
  if (end === sanitized.length) return sanitized

  // The first excluded code point may belong to a cluster that started inside the budget.
  graphemes ??= new Intl.Segmenter('und', { granularity: 'grapheme' })
  const segments = graphemes.segment(sanitized)
  let excluded = segments.containing(end)
  while (excluded !== undefined) {
    const prefix = visiblePrefix(sanitized, excluded.index)
    if (prefix === null || prefix.length === excluded.index) return prefix
    // Trimming a space can split it from a prepended mark. Recheck the shorter boundary.
    excluded = segments.containing(prefix.length)
  }
  return null
}

export type BoundedTextParseResult =
  | { readonly ok: true; readonly value: string | null }
  | { readonly ok: false }

export function parseOptionalBoundedText(
  raw: unknown,
  maxCodePoints: number,
): BoundedTextParseResult {
  if (raw === undefined || raw === null) {
    return { ok: true, value: null }
  }
  if (typeof raw !== 'string') {
    return { ok: false }
  }
  // Sanitize before checking the codepoint limit so overlong operator input fails explicitly
  // instead of silently truncating notes or on-chain transaction hashes, while leading/trailing
  // whitespace and stripped control characters do not trigger false rejections.
  const sanitized = sanitizePlainText(raw)
  if (sanitized === null) {
    return { ok: true, value: null }
  }
  if (codePointPrefixEnd(sanitized, maxCodePoints) < sanitized.length) {
    return { ok: false }
  }
  return { ok: true, value: sanitized }
}

function stripTrailingZeros(digits: string): string {
  let end = digits.length
  while (end > 0 && digits[end - 1] === '0') end -= 1
  return digits.slice(0, end)
}

function trimTrailingDecimalZeros(fixed: string): string {
  const dotIndex = fixed.indexOf('.')
  if (dotIndex === -1) return fixed
  const fraction = stripTrailingZeros(fixed.slice(dotIndex + 1))
  return fraction.length > 0 ? `${fixed.slice(0, dotIndex)}.${fraction}` : fixed.slice(0, dotIndex)
}

function normalizeDecimalString(rawAmount: string | number): string | null {
  if (typeof rawAmount === 'number') {
    if (!Number.isFinite(rawAmount) || rawAmount <= 0) return null
    const text = rawAmount.toString()
    if (!text.includes('e') && !text.includes('E')) return text
    // Expand scientific notation without introducing float rounding drift beyond 8 decimals.
    return trimTrailingDecimalZeros(rawAmount.toFixed(8))
  }
  const trimmed = rawAmount.trim()
  return trimmed.length > 0 ? trimmed : null
}

interface NormalizedFraction {
  readonly digits: string
  readonly minorDigits: number
}

function resolveNormalizedFraction(
  fraction: string,
  knownDigits: number | undefined,
): NormalizedFraction | null {
  const significant = stripTrailingZeros(fraction)
  if (knownDigits !== undefined) {
    if (significant.length > knownDigits) return null
    return {
      digits: significant.padEnd(knownDigits, '0'),
      minorDigits: knownDigits,
    }
  }
  if (significant.length > MAX_INFERRED_MINOR_DIGITS) return null
  // Keep explicit precision within the cap (e.g. "10.50" CAD -> 2 digits),
  // while stripping insignificant trailing zeros beyond the cap.
  const digits = fraction.length <= MAX_INFERRED_MINOR_DIGITS ? fraction : significant
  return { digits, minorDigits: digits.length }
}

export function parseFixedPointAmount(
  rawAmount: string | number,
  rawCurrency: string,
): ParsedMoney | null {
  const currency = rawCurrency.trim().toUpperCase()
  if (!ISO_CURRENCY_PATTERN.test(currency)) return null

  const normalized = normalizeDecimalString(rawAmount)
  if (normalized === null) return null

  const match = DECIMAL_AMOUNT_PATTERN.exec(normalized)
  if (match === null) return null

  const wholePart = match[1] ?? ''
  const fractionPart = match[2] ?? ''
  const knownDigits = isKnownCurrency(currency)
    ? KNOWN_CURRENCY_DECIMALS[currency]
    : undefined
  const fraction = resolveNormalizedFraction(fractionPart, knownDigits)
  if (fraction === null) return null

  const amountMinor = Number(`${wholePart}${fraction.digits}`)
  if (!Number.isSafeInteger(amountMinor) || amountMinor <= 0) return null

  return {
    amountMinor,
    currency,
    minorDigits: fraction.minorDigits,
    knownCurrency: knownDigits !== undefined,
  }
}

export function parseCryptoUsdAmount(rawAmount: string | number): number | null {
  const parsed = parseFixedPointAmount(rawAmount, 'USD')
  if (parsed === null) return null
  if (parsed.amountMinor < MIN_CRYPTO_USD_MINOR || parsed.amountMinor > MAX_CRYPTO_USD_MINOR) {
    return null
  }
  return parsed.amountMinor
}

export function formatUsdMinorForInvoice(usdMinor: number): string {
  const whole = Math.floor(usdMinor / 100)
  const fraction = String(usdMinor % 100).padStart(2, '0')
  return `${whole}.${fraction}`
}
