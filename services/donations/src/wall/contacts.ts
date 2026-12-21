import { mailSuffixKind } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const NEXT_ADDRESS = new RegExp('^' + EMAIL_HEAD.source, 'i')
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const WORD_BEFORE_HANDLE = /^[a-z]+\s+@/i
const MAILBOX_LABEL = /(?:邮箱(?:地址)?|\bmy\s+e-?mail|\be-?mail\s+address)$/iu
const CONTACT_NOUN = /\b(?:e-?mail|contact)$/iu
const LABEL_SEPARATOR = /[:,\p{Dash}]$/u
const ADDRESS_LEAD_IN = /(?:[是为]|\b(?:is|at|me(?:\s+at)?)|\([\p{L}\p{M}\s-]+\))$/iu
const DIRECT_THANKS = /(?<![a-z0-9._%+-])(?:thank(?:s|\s+you)|kudos|cheers)$/i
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

// An embedded noun like "email" in "adding email support @Bob" is a topic.
// A label on its own, a separator or a direct introduction identifies an address.
function introducesAddress(before: string): boolean {
  const prefix = before.trimEnd()
  const introduction = prefix.replace(LABEL_SEPARATOR, '').trimEnd()
  const label = introduction.replace(ADDRESS_LEAD_IN, '').trimEnd()
  if (MAILBOX_LABEL.test(label)) return true
  const noun = CONTACT_NOUN.exec(label)
  return noun !== null && (noun.index === 0 || label !== prefix)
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

type SpacedEmail = 'address' | 'mention' | 'possibleLink'

// Classify the original sentence before applying the display limit. A cut
// through the handle or the first word of a reply cannot turn it into mail.
function classifySpacedEmail(full: string, head: RegExpExecArray, suffix: string): SpacedEmail {
  const kind = mailSuffixKind(suffix)
  if (kind === 'known' || !WORD_BEFORE_HANDLE.test(head[0])) return 'address'
  const following = full.slice(head.index + head[0].length)
  // Numeric groups belong to phone review. Link review sees the visible URL.
  if (!/[a-z]/i.test(suffix) || following.startsWith('://', suffix.length)) return 'mention'

  const handleStart = head.index + head[0].indexOf('@')
  const thanked = DIRECT_THANKS.test(full.slice(0, handleStart).trimEnd())
  if (suffix.includes('.')) {
    return thanked || following[suffix.length] === '/' ? 'possibleLink' : 'address'
  }

  const reply = startsReply(following)
  // A dual-use suffix needs both signs of a conversation ("Thanks @Bob. Me too!").
  if (kind === 'ambiguous') return thanked && reply ? 'mention' : 'address'
  // A single label without a reply completes the address even if the display
  // stops at the period. A separate contact is checked at its own boundary.
  return thanked || reply ? 'mention' : 'address'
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
