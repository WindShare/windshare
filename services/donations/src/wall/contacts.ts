import { isVisibleMailSuffix, mailSuffixKind, type MailSuffix } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const NEXT_ADDRESS = new RegExp('^' + EMAIL_HEAD.source, 'i')
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const PLAIN_MENTION = /^[a-z]+\s+@/i
const CLAUSE_BOUNDARY = /[\p{Sentence_Terminal}@;]/u
const CONTACT_LABEL = /邮箱|\b(?:e-?mail|contact)\b/giu
const FIELD_SEPARATOR = /[:,\p{Dash}\p{Close_Punctuation}]$/u
const DIRECT_THANKS = /(?<![a-z0-9._%+-])thank(?:s|\s+you)$/i
const REACTION = /^\s*[!?\p{Extended_Pictographic}]/u
const CONTINUATION = /^[\s’']+\p{Script=Latin}/u
const SENTENCE_END = /\p{Sentence_Terminal}/u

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

// The source may complete a clipped address. Only a visible continuation
// can show that an embedded reference to email concerns a feature.
function introducesAddress(clause: string, suffix: string, visibleTail: string): boolean {
  const label = [...clause.matchAll(CONTACT_LABEL)].at(-1)
  if (!label) return false
  if (label.index === 0 || !/mail$/i.test(label[0]) || FIELD_SEPARATOR.test(clause)) return true
  if (!CONTINUATION.test(visibleTail) || /\s\p{Dash}\s/u.test(clause)) return true
  return !clause.includes(',', label.index) && mailSuffixKind(suffix) !== 'unknown'
}

type SpacedEmail = 'address' | 'mention' | 'possibleLink'

// A country code can start a sentence but punctuation alone cannot turn
// it into a reply. Trailing acknowledgments can also follow a mailbox.
function isReply(kind: Exclude<MailSuffix, 'known' | 'unknown'>, clause: string, head: string, tail: string): boolean {
  if (kind === 'otherTld' && REACTION.test(tail)) return true
  if (!CONTINUATION.test(tail)) return false
  const [opening = ''] = tail.split(SENTENCE_END, 1)
  if (DIRECT_THANKS.test(opening)) return false
  const local = head.slice(0, head.indexOf('@')).trimEnd()
  if (DIRECT_THANKS.test(clause + ' ' + local)) return true
  if (kind === 'country') return tail[opening.length] !== '.' || /\p{Script=Latin}/u.test(clause)
  return kind === 'otherTld' && /\p{Extended_Pictographic}/u.test(opening)
}

// Only a plain word before a handle can be part of a social mention.
// A Latin word may continue beyond the ASCII domain match.
function classifySpacedEmail(clause: string, head: string, suffix: string, tail: string): SpacedEmail {
  const kind = mailSuffixKind(suffix)
  if (!PLAIN_MENTION.test(head) || kind === 'known') return 'address'
  if (!/[a-z]/i.test(suffix) || tail.startsWith('://')) return 'mention'
  if (suffix.includes('.')) return tail.startsWith('/') ? 'possibleLink' : 'address'
  if (kind === 'unknown' || /^\p{Script=Latin}/u.test(tail)) return 'mention'
  if (FIELD_SEPARATOR.test(clause)) return 'address'
  return isReply(kind, clause, head, tail) ? 'mention' : 'address'
}

// A second mention cannot borrow the suffix of an address, as in
// "alice @example. com @Bob. Great work!".
function startsSeparateAddress(text: string): boolean {
  const next = NEXT_ADDRESS.exec(text)
  if (!next?.[1]) return false
  if (!MENTION_END.test(next[0])) return true
  return classifySpacedEmail('', next[0], next[1], text.slice(next[0].length + next[1].length)) !== 'mention'
}

function hasVisibleEmail(visible: string, full: string, head: RegExpExecArray, suffix: string): boolean {
  const clause = full.slice(0, head.index).trimEnd().split(CLAUSE_BOUNDARY).at(-1)?.trimStart() ?? ''
  const suffixStart = head.index + head[0].length
  const suffixEnd = suffixStart + suffix.length
  if (introducesAddress(clause, suffix, visible.slice(suffixEnd))) return true

  const clipped = suffixStart < visible.length && visible.length < suffixEnd
  if (clipped && isVisibleMailSuffix(visible.slice(suffixStart))) return true

  const tail = full.slice(suffixEnd)
  // A reaction entirely outside the display cannot clear a visible domain.
  if (visible.length === suffixEnd && REACTION.test(tail) && isVisibleMailSuffix(suffix)) return true
  const following = full.slice(suffixStart)
  const kind = classifySpacedEmail(clause, head[0], suffix, tail)
  if (suffixStart >= visible.length) {
    return kind === 'address' && !startsSeparateAddress(following)
  }
  return kind !== 'mention'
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
