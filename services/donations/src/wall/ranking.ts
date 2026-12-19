import {
  TOP_SUPPORTERS_LIMIT,
  isKnownCurrency,
  type KnownCurrency,
  type PublicWallEntry,
} from '../model'
import { HAN_VARIANTS, HAN_VARIANTS_REVISION } from './han-variants.generated'

const MAX_RANKABLE_MINOR_DIGITS = 4
const RANKING_RULE_VERSION = 5

// Fixed reference micro-USD per 1 major currency unit, used solely to establish a
// stable cross-currency ordering for Top Supporters without rewriting original amounts.
export const REFERENCE_MICRO_USD_PER_MAJOR: Readonly<Record<KnownCurrency, bigint>> = Object.freeze({
  USD: 1_000_000n,
  CNY: 138_000n,
  EUR: 1_080_000n,
  GBP: 1_270_000n,
  JPY: 6_500n,
  HKD: 128_000n,
  TWD: 31_000n,
  CAD: 720_000n,
  AUD: 650_000n,
  SGD: 745_000n,
  CHF: 1_130_000n,
  KRW: 720n,
  NZD: 590_000n,
})

function compareCodeUnitStrings(a: string, b: string): number {
  if (a === b) return 0
  return a < b ? -1 : 1
}

// Canonical rule signature embedded into the persisted wall projection fingerprint so
// changes to name matching, FX rates, or the limit trigger automatic rebuilds.
export const RANKING_RULE_SIGNATURE = [
  `v${RANKING_RULE_VERSION}`,
  `han=${HAN_VARIANTS_REVISION}`,
  `limit=${TOP_SUPPORTERS_LIMIT}`,
  `maxDigits=${MAX_RANKABLE_MINOR_DIGITS}`,
  ...Object.entries(REFERENCE_MICRO_USD_PER_MAJOR)
    .toSorted(([a], [b]) => compareCodeUnitStrings(a, b))
    .map(([currency, rate]) => `${currency}:${rate.toString()}`),
].join('|')

export interface RankableSupporterEntry {
  readonly id: string
  readonly displayName: string | null
  readonly amountMinor: number
  readonly currency: string
  readonly minorDigits: number
  readonly donatedAt: number
}

// Scale every entry onto a common 10^-4 major-unit denominator so currencies with
// 0..4 minor digits compare via exact BigInt arithmetic without float rounding.
export function computeComparableUsdScore(
  amountMinor: number,
  currency: string,
  minorDigits: number,
): bigint | null {
  if (!Number.isSafeInteger(amountMinor) || amountMinor <= 0) return null
  if (
    !Number.isSafeInteger(minorDigits)
    || minorDigits < 0
    || minorDigits > MAX_RANKABLE_MINOR_DIGITS
  ) {
    return null
  }
  const normalizedCurrency = currency.trim().toUpperCase()
  if (!isKnownCurrency(normalizedCurrency)) return null
  const microUsdPerMajor = REFERENCE_MICRO_USD_PER_MAJOR[normalizedCurrency]
  const scale = 10n ** BigInt(MAX_RANKABLE_MINOR_DIGITS - minorDigits)
  return BigInt(amountMinor) * microUsdPerMajor * scale
}

const HAS_IGNORABLE = /\p{Default_Ignorable_Code_Point}/u
const ARABIC_LETTER = String.raw`[\p{Letter}&&\p{Script=Arabic}]`

// Match whole display sequences first. A loose joiner, selector or tag must
// never give an otherwise identical name a second slot on the wall.
const NAME_FORMATTING = new RegExp([
  // RGI covers emoji-style variants, joined emoji and tagged flags. A request
  // for text style only changes the default on emoji-style pictographs.
  String.raw`[\p{Extended_Pictographic}&&\p{Emoji_Presentation}]\uFE0E`,
  String.raw`\p{RGI_Emoji}`,
  // Persian names can rely on an explicit break between cursive letters.
  String.raw`(?<=${ARABIC_LETTER}\p{Mark}*)\p{Join_Control}(?=${ARABIC_LETTER})`,
  // Only the original adjacent pair may request a glyph. Removing stray
  // characters first could manufacture a variant the donor never entered.
  String.raw`(\p{Unified_Ideograph})(\p{Variation_Selector})`,
  String.raw`(\p{Default_Ignorable_Code_Point})`,
].join('|'), 'gv')

function foldNameFormatting(
  sequence: string,
  ideograph: string | undefined,
  selector: string | undefined,
  stray: string | undefined,
): string {
  if (stray !== undefined) return ''
  if (ideograph === undefined || selector === undefined) return sequence
  const assigned = HAN_VARIANTS.some(([selectors, bases]) =>
    selectors.includes(selector) && bases.includes(ideograph))
  return assigned ? sequence : ideograph
}

const WIDTH_FORMS = /[\uFF01-\uFFEE]/gu
// Halfwidth jamo have gaps in code point order, but their width counterparts are contiguous.
const HALFWIDTH_JAMO = 'ﾡﾢﾣﾤﾥﾦﾧﾨﾩﾪﾫﾬﾭﾮﾯﾰﾱﾲﾳﾴﾵﾶﾷﾸﾹﾺﾻﾼﾽﾾￂￃￄￅￆￇￊￋￌￍￎￏￒￓￔￕￖￗￚￛￜ'
const FIRST_COMPATIBILITY_JAMO = 0x3131

function foldWidth(form: string): string {
  // NFKC recursively decomposes the spacing macron and turns standalone jamo
  // into joining letters. Stop at the width mapping to preserve those distinctions.
  if (form === '￣') return '¯'
  const index = HALFWIDTH_JAMO.indexOf(form)
  if (index >= 0) return String.fromCharCode(FIRST_COMPATIBILITY_JAMO + index)
  return form.normalize('NFKC')
}

export function normalizeSupporterNameKey(displayName: string | null): string | null {
  if (displayName === null) return null
  const name = HAS_IGNORABLE.test(displayName)
    ? displayName.replace(NAME_FORMATTING, foldNameFormatting)
    : displayName
  // Compose across width boundaries (e.g. a fullwidth letter and its accent)
  // without collapsing superscripts or enclosed symbols elsewhere in the name.
  const key = name
    .replace(WIDTH_FORMS, foldWidth)
    .normalize('NFC')
    .trim()
    .replace(/\s+/g, ' ')
    .toLowerCase()
  return key.length === 0 ? null : key
}

interface ScoredSupporter<T extends RankableSupporterEntry> {
  readonly entry: T
  readonly score: bigint
  readonly nameKey: string | null
}

function compareScoredSupporters<T extends RankableSupporterEntry>(
  a: ScoredSupporter<T>,
  b: ScoredSupporter<T>,
): number {
  if (a.score !== b.score) {
    return a.score > b.score ? -1 : 1
  }
  if (a.entry.donatedAt !== b.entry.donatedAt) {
    return a.entry.donatedAt - b.entry.donatedAt
  }
  if (a.entry.id === b.entry.id) return 0
  return a.entry.id < b.entry.id ? -1 : 1
}

// The highest single donation represents each display name. Once K distinct names or
// anonymous entries outrank a candidate, later donations can never bring it back into Top-K.
export class TopSupportersAccumulator<T extends RankableSupporterEntry = PublicWallEntry> {
  private readonly limit: number
  private readonly best: ScoredSupporter<T>[] = []

  constructor(limit: number = TOP_SUPPORTERS_LIMIT) {
    this.limit = Math.max(0, limit)
  }

  add(entry: T): void {
    if (this.limit === 0) return
    const score = computeComparableUsdScore(entry.amountMinor, entry.currency, entry.minorDigits)
    if (score === null) return
    // Keep incremental merges idempotent even when an anonymous entry is re-supplied.
    if (this.best.some(item => item.entry.id === entry.id)) return

    this.insertCandidate({
      entry,
      score,
      nameKey: normalizeSupporterNameKey(entry.displayName),
    })
  }

  result(): T[] {
    return this.best.map(item => item.entry)
  }

  private insertCandidate(candidate: ScoredSupporter<T>): void {
    if (candidate.nameKey !== null) {
      const existingIndex = this.best.findIndex(item => item.nameKey === candidate.nameKey)
      if (existingIndex !== -1) {
        const existing = this.best[existingIndex]
        if (existing !== undefined && compareScoredSupporters(candidate, existing) < 0) {
          this.best[existingIndex] = candidate
          this.bubbleLeft(existingIndex)
        }
        return
      }
    }

    if (this.best.length < this.limit) {
      this.best.push(candidate)
      this.bubbleLeft(this.best.length - 1)
      return
    }

    const worstIndex = this.best.length - 1
    const worst = this.best[worstIndex]
    if (worst !== undefined && compareScoredSupporters(candidate, worst) < 0) {
      this.best[worstIndex] = candidate
      this.bubbleLeft(worstIndex)
    }
  }

  private bubbleLeft(startIndex: number): void {
    for (let index = startIndex; index > 0; index -= 1) {
      const current = this.best[index]
      const previous = this.best[index - 1]
      if (current === undefined || previous === undefined) break
      if (compareScoredSupporters(current, previous) >= 0) break
      this.best[index] = previous
      this.best[index - 1] = current
    }
  }
}

export function selectTopSupporters<T extends RankableSupporterEntry>(
  entries: Iterable<T>,
  limit: number = TOP_SUPPORTERS_LIMIT,
): T[] {
  if (limit <= 0) return []
  const accumulator = new TopSupportersAccumulator<T>(limit)
  for (const entry of entries) {
    accumulator.add(entry)
  }
  return accumulator.result()
}
