import {
  KNOWN_CURRENCY_DECIMALS,
  MAX_CRYPTO_USD_MINOR,
  MIN_CRYPTO_USD_MINOR,
  isKnownCurrency,
} from './model'

const MAX_INFERRED_MINOR_DIGITS = 4
const ISO_CURRENCY_PATTERN = /^[A-Z]{3}$/
const DECIMAL_AMOUNT_PATTERN = /^(\d+)(?:\.(\d+))?$/
// A run of discarded controls must not join unrelated digits for review.
// One zero-width space records the boundary without retaining overrides or NULs.
const CONTROL_RUN = /[\p{Cc}\p{Bidi_Control}\u00AD\u200B\u2060\uFEFF\u2028\u2029]+/gu
const LINE_SPACE = /[\r\n\t\u2028\u2029]/u
const REMOVED_BOUNDARY = '\u200B'
const VISIBLE_CONTENT_PATTERN = /[^\s\p{Default_Ignorable_Code_Point}]/u

export interface ParsedMoney {
  readonly amountMinor: number
  readonly currency: string
  readonly minorDigits: number
  readonly knownCurrency: boolean
}

function cleanPlainText(raw: string | null | undefined) {
  if (raw === null || raw === undefined) return null
  // A line break still separates words when discarded controls surround it.
  const source = raw.replace(CONTROL_RUN, run => LINE_SPACE.test(run) ? ' ' : REMOVED_BOUNDARY).trim()
  const unmarked = source.replaceAll(REMOVED_BOUNDARY, '')
  const full = unmarked.trim()
  if (!VISIBLE_CONTENT_PATTERN.test(full)) return null
  return { full, source, leading: unmarked.length - unmarked.trimStart().length }
}

export function sanitizePlainText(raw: string | null | undefined): string | null {
  return cleanPlainText(raw)?.full ?? null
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

// Grapheme clipping applies to the cleaned display. Restore discarded boundaries
// inside that prefix without charging them against the display budget.
function sourcePrefix(source: string, end: number): string {
  for (let i = 0; i < end; i++) {
    if (source[i] === REMOVED_BOUNDARY) end++
  }
  return source.slice(0, end)
}

export function prepareDisplayField(raw: string | null, maxCodePoints: number) {
  const cleaned = cleanPlainText(raw)
  if (cleaned === null) return null
  const { full, source, leading } = cleaned
  const visible = truncateForDisplay(full, maxCodePoints)
  if (visible === null) return { full, visible }
  let prefix = visible
  if (source !== full) {
    prefix = visible === full ? source : sourcePrefix(source, leading + visible.length)
  }
  return { full, visible, source, prefix }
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
