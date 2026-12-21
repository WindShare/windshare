import { mailSuffixKind, type MailSuffix } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const NEXT_ADDRESS = new RegExp('^' + EMAIL_HEAD.source, 'i')
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const PLAIN_MENTION = /^([a-z]+)\s+@/i
const CLAUSE_BOUNDARY = /[\p{Sentence_Terminal}@;]/u
const CONTACT_LABEL = /邮箱|\b(?:e-?mail|contact)\b/giu
const LABEL_SEPARATOR = /[:,\p{Dash}\p{Close_Punctuation}]$/u
const DIRECT_THANKS = /\b(?:thank(?:s|\s+you)|kudos|cheers|bravo|merci)$/i
const SENTENCE_END = /\p{Sentence_Terminal}/u
const REACTION = /[!?\p{Extended_Pictographic}]/u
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

// Feedback can mention email as a topic. A domain in the same phrase
// outweighs that interpretation, even when the message begins with thanks.
function introducesAddress(clause: string, suffix: string): boolean {
  const label = [...clause.matchAll(CONTACT_LABEL)].at(-1)
  if (!label) return false
  if (LABEL_SEPARATOR.test(clause) || !/mail$/i.test(label[0])) return true
  const lead = clause.slice(0, label.index).trim()
  const topic = /\bthe$/i.test(lead) || /^thanks?\b[^,]*$/i.test(lead)
  if (!topic) return true
  return !clause.includes(',', label.index) && mailSuffixKind(suffix) !== 'unknown'
}

type MentionContext = 'thanks' | 'prose' | 'bare'

function mentionContext(clause: string, local: string): MentionContext {
  if (DIRECT_THANKS.test(clause + ' ' + local)) return 'thanks'
  return /\p{Script=Latin}/u.test(clause) ? 'prose' : 'bare'
}

// Later prose cannot clear a standalone address. A name in a sentence
// followed by a non-domain word needs no reaction mark to count as prose.
function isReply(following: string, kind: Exclude<MailSuffix, 'known'>, context: MentionContext): boolean {
  if (kind !== 'unknown' && context === 'bare') return false
  if (kind === 'unknown' && context !== 'bare') return true

  const [opening = ''] = following.split(SENTENCE_END, 1)
  const continuation = (opening.match(LATIN_WORD) ?? []).slice(1).join(' ')
  const hasReplyText = continuation !== '' && !/^thank(?:s|\s+you)$/i.test(continuation)
  if (kind === 'ambiguous') return context === 'thanks' && hasReplyText
  if (context === 'thanks' || hasReplyText) return true
  return context === 'prose' && REACTION.test(following.slice(0, opening.length + 1))
}

type SpacedEmail = 'address' | 'mention' | 'possibleLink'

function classifySpacedEmail(clause: string, head: string, suffix: string, following: string): SpacedEmail {
  const kind = mailSuffixKind(suffix)
  const local = PLAIN_MENTION.exec(head)?.[1]
  if (kind === 'known' || !local) return 'address'
  // Numeric groups belong to phone review. Link review sees the visible URL.
  if (!/[a-z]/i.test(suffix) || following.startsWith('://', suffix.length)) return 'mention'
  const context = mentionContext(clause, local)
  if (suffix.includes('.')) {
    return context === 'thanks' || following[suffix.length] === '/' ? 'possibleLink' : 'address'
  }
  return isReply(following, kind, context) ? 'mention' : 'address'
}

// A second mention cannot borrow the suffix of an address, as in
// "alice @example. com @Bob. Great work!".
function startsSeparateAddress(text: string): boolean {
  const next = NEXT_ADDRESS.exec(text)
  if (!next?.[1]) return false
  if (!MENTION_END.test(next[0])) return true
  return classifySpacedEmail('', next[0], next[1], text.slice(next[0].length)) !== 'mention'
}

function hasVisibleEmail(visible: string, full: string, head: RegExpExecArray, suffix: string): boolean {
  const clause = full.slice(0, head.index).trimEnd().split(CLAUSE_BOUNDARY).at(-1) ?? ''
  if (introducesAddress(clause, suffix)) return true

  const suffixStart = head.index + head[0].length
  const following = full.slice(suffixStart)
  const kind = classifySpacedEmail(clause, head[0], suffix, following)
  if (suffixStart >= visible.length) {
    return kind === 'address' && !startsSeparateAddress(following)
  }

  // A possible link only matters once visible. An extension beyond the
  // display cannot erase a recognizable suffix such as ".info".
  if (kind !== 'mention') return true
  if (suffixStart + suffix.length <= visible.length) return false
  const prefix = mailSuffixKind(visible.slice(suffixStart))
  return prefix === 'known' || prefix === 'ambiguous'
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
