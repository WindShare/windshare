import { mailSuffixKind } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const NEXT_ADDRESS = new RegExp('^' + EMAIL_HEAD.source, 'i')
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const PLAIN_MENTION = /^[a-z]+\s+@([a-z0-9-]+)/i
const CONTACT_LABEL = /邮箱|\b(?:e-?mail|contact)\b/giu
const LABEL_BOUNDARY = /[\p{Sentence_Terminal}@;]/u
const LABEL_SEPARATOR = /[:\p{Dash}\p{Close_Punctuation}]$/u
const WORD = /[\p{L}\p{M}]+/gu
const MAX_LABEL_GAP_WORDS = 2
const MAX_SHORT_WORD_LETTERS = 3
const DIRECT_THANKS = /(?<![a-z0-9._%+-])thank(?:s|\s+you)$/i
const SENTENCE_END = /\p{Sentence_Terminal}/u
const LATIN_WORD = /[\p{Script=Latin}\p{M}]+/gu
const REACTION_MARK = /[!?\p{Extended_Pictographic}]/u
const MAX_COMPACT_HANDLE_LETTERS = 5

// A formatting mark can separate a phone from another digit or occur inside it.
// Consume marks only between digits so the outer guards still reject continuous order IDs.
const DIGIT_GAP = String.raw`\p{Default_Ignorable_Code_Point}*`
const GROUP_SPACE = String.raw`[\s\p{Default_Ignorable_Code_Point}]*`
const MOBILE_SEPARATOR = String.raw`${GROUP_SPACE}(?:[.\p{Dash}]${GROUP_SPACE})?`
const COUNTRY_CODE = String.raw`\+${DIGIT_GAP}8${DIGIT_GAP}6`
const MOBILE_PREFIX = String.raw`1${DIGIT_GAP}[3-9]${DIGIT_GAP}\d`
const FOUR_DIGITS = String.raw`\d(?:${DIGIT_GAP}\d){3}`
const MAINLAND_MOBILE = new RegExp(
  String.raw`(?<!\d)(?:${COUNTRY_CODE}${MOBILE_SEPARATOR})?${MOBILE_PREFIX}(?:${MOBILE_SEPARATOR}${FOUR_DIGITS}){2}(?!\d)`,
  'u',
)

export function containsMobile(visible: string, full: string): boolean {
  if (MAINLAND_MOBILE.test(visible)) return true
  if (visible === full) return false
  const start = full.search(MAINLAND_MOBILE)
  return start >= 0 && start < visible.length
}

function isShortWord(word: string): boolean {
  return word.length <= MAX_SHORT_WORD_LETTERS
}

// A label and its qualifier can stand alone. In a longer sentence an
// embedded mention of email needs a separator or short connecting words
// to distinguish a contact prompt from feedback about an email feature.
function introducesAddress(before: string): boolean {
  const clause = before.trimEnd().split(LABEL_BOUNDARY).at(-1) ?? ''
  const label = [...clause.matchAll(CONTACT_LABEL)].at(-1)
  if (!label) return false
  const gap = clause.slice(label.index + label[0].length)
  const words = gap.match(WORD) ?? []
  if (words.length > MAX_LABEL_GAP_WORDS) return false
  const leading = clause.slice(0, label.index).match(WORD) ?? []
  if (LABEL_SEPARATOR.test(gap) || leading.length === 0) return true
  const nearest = words.at(-1)
  if (!nearest) return leading.length === 1
  return leading.length === 1 ? isShortWord(nearest) : words.every(isShortWord)
}

// A trailing acknowledgment can follow both a domain and a reply. Use only
// the opening fragment so a later sentence cannot clear an address.
function startsReply(text: string, kind: 'ambiguous' | 'unknown', handle: string): boolean {
  const [opening = ''] = text.split(SENTENCE_END, 1)
  const words = opening.match(LATIN_WORD) ?? []
  const phrase = words.join(' ')
  const thanks = DIRECT_THANKS.exec(phrase)
  const prose = phrase.slice(0, thanks?.index).trimEnd()
  const brief = words.length > 0 && words.every(isShortWord)
  // A dual-use suffix must be part of a reply. A bare label with punctuation
  // is still an address, even if that punctuation is an exclamation mark.
  if (kind === 'ambiguous') return prose.includes(' ') && brief
  if (prose.includes(' ') || thanks?.index === 0) return true
  // A lone reaction is weak evidence. Limit this exception to compact
  // handles so punctuation on its own cannot excuse every unknown suffix.
  return handle.length <= MAX_COMPACT_HANDLE_LETTERS && REACTION_MARK.test(text.slice(0, opening.length + 1))
}

type SpacedEmail = 'address' | 'mention' | 'possibleLink'

// Classify the original sentence before applying the display limit. A cut
// through the handle or the first word of a reply cannot turn it into mail.
function classifySpacedEmail(full: string, head: RegExpExecArray, suffix: string): SpacedEmail {
  const kind = mailSuffixKind(suffix)
  const handle = PLAIN_MENTION.exec(head[0])?.[1]
  if (kind === 'known' || !handle) return 'address'
  const following = full.slice(head.index + head[0].length)
  // Numeric groups belong to phone review. Link review sees the visible URL.
  if (!/[a-z]/i.test(suffix) || following.startsWith('://', suffix.length)) return 'mention'

  const handleStart = head.index + head[0].indexOf('@')
  const thanked = DIRECT_THANKS.test(full.slice(0, handleStart).trimEnd())
  if (suffix.includes('.')) {
    return thanked || following[suffix.length] === '/' ? 'possibleLink' : 'address'
  }

  if (kind === 'unknown' && thanked) return 'mention'
  return startsReply(following, kind, handle) ? 'mention' : 'address'
}

// A second mention cannot borrow the suffix of an address, as in
// "alice @example. com @Bob. Great work!".
function startsSeparateAddress(text: string): boolean {
  const next = NEXT_ADDRESS.exec(text)
  if (!next?.[1]) return false
  return !MENTION_END.test(next[0]) || classifySpacedEmail(text, next, next[1]) !== 'mention'
}

function hasVisibleEmail(visible: string, full: string, head: RegExpExecArray, suffix: string): boolean {
  if (introducesAddress(full.slice(0, head.index))) return true
  const kind = classifySpacedEmail(full, head, suffix)
  const suffixStart = head.index + head[0].length
  if (suffixStart >= visible.length) {
    return kind === 'address' && !startsSeparateAddress(full.slice(suffixStart))
  }

  // A possible link only matters once visible. An extension beyond the
  // display cannot erase a recognizable suffix such as ".info".
  if (kind !== 'mention') return true
  return suffixStart + suffix.length > visible.length && mailSuffixKind(visible.slice(suffixStart)) !== 'unknown'
}

export function inspectEmails(visible: string, full: string) {
  if (!full.includes('@')) return { hasEmail: false, outsideEmails: visible }

  let hasEmail = false
  let outsideEmails = ''
  let cursor = 0
  for (const head of full.matchAll(EMAIL_HEAD)) {
    if (head.index >= visible.length) break
    const suffix = head[1]
    if (!suffix) continue
    const separated = MENTION_END.test(head[0])
    if (separated && !hasVisibleEmail(visible, full, head, suffix)) continue

    // After a possible handle the next word can be a separate link even
    // when the address itself warrants review.
    hasEmail = true
    outsideEmails += visible.slice(cursor, head.index) + ' '
    cursor = head.index + head[0].length + (separated ? 0 : suffix.length)
  }
  return { hasEmail, outsideEmails: outsideEmails + visible.slice(cursor) }
}
