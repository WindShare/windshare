import { mailSuffixKind } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
// A mail label can introduce the address through intervening words, but
// must not carry over from a previous sentence or another contact.
const MAIL_CONTEXT = /(?:邮箱|\be-?mail\b)[\p{L}\p{M}\s:]*$/iu
const WORD_BEFORE_HANDLE = /^[a-z]+\s+@/i
const DIRECT_THANKS = /(?<![a-z0-9._%+-])thank(?:s|\s+you)$/i
const SENTENCE_END = /\p{Sentence_Terminal}/u
const LATIN_WORD = /[\p{Script=Latin}\p{M}]+/gu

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

// Only the opening words matter. A trailing acknowledgment can follow a
// domain ("Museum Thanks!") or a reply ("Great work, thanks!").
function startsReply(text: string): boolean {
  const [opening = ''] = text.split(SENTENCE_END, 1)
  const words = opening.match(LATIN_WORD)?.join(' ') ?? ''
  const thanks = DIRECT_THANKS.exec(words)
  const prose = words.slice(0, thanks?.index).trimEnd()
  return thanks?.index === 0 || prose.includes(' ')
}

// A new address or link beyond a complete mention has its own visibility
// boundary. Without that separation a multi-label tail can complete a domain.
function isSeparateText(suffix: string, tail: string, thanked: boolean): boolean {
  if (tail.trimStart().startsWith('@')) return true
  if (mailSuffixKind(suffix) !== 'unknown') return false
  return !suffix.includes('.') || thanked || tail.startsWith('/')
}

function isMention(visible: string, full: string, head: RegExpExecArray, suffix: string): boolean {
  if (!WORD_BEFORE_HANDLE.test(head[0]) || MAIL_CONTEXT.test(visible.slice(0, head.index))) return false

  const suffixStart = head.index + head[0].length
  const suffixEnd = suffixStart + suffix.length
  const handleStart = head.index + head[0].indexOf('@')
  const thanked = handleStart < visible.length && DIRECT_THANKS.test(visible.slice(0, handleStart).trimEnd())
  if (suffixStart >= visible.length) {
    const complete = visible.slice(head.index) === head[0].trimEnd()
    return (complete || thanked) && isSeparateText(suffix, full.slice(suffixEnd), thanked)
  }

  const kind = mailSuffixKind(suffix)
  if (kind === 'known' || suffix.includes('.') || full.startsWith('://', suffixEnd)) return false
  // Extending a visible ".info" to "information" outside the display
  // limit cannot remove contact evidence already visible on the wall.
  if (suffixEnd > visible.length && mailSuffixKind(visible.slice(suffixStart)) !== 'unknown') return false

  const reply = startsReply(visible.slice(suffixStart))
  // Dual-use suffixes need both signs of a conversation ("Thanks @Bob. Me too!").
  return kind === 'ambiguous' ? thanked && reply : thanked || reply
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
    if (separated && isMention(visible, full, head, suffix)) continue

    // After a possible handle the next word can be a separate link even
    // when the address itself warrants review.
    hasEmail = true
    outsideEmails += visible.slice(cursor, head.index) + ' '
    cursor = head.index + head[0].length + (separated ? 0 : suffix.length)
  }
  return { hasEmail, outsideEmails: outsideEmails + visible.slice(cursor) }
}
