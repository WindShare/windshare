import { isVisibleMailSuffix, mailSuffixKind } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const NEXT_ADDRESS = new RegExp('^' + EMAIL_HEAD.source, 'i')
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const PLAIN_MENTION = /^([a-z]+)\s+@/i
const CLAUSE_BOUNDARY = /[\p{Sentence_Terminal}@;]|\s\p{Dash}\s/u
const CONTACT_FIELD = /邮箱|\b(?:contact|my\s+e-?mail|e-?mail\s+(?:address|me))\b/iu
const EMAIL_LABEL = /\be-?mail\b/gi
const LABEL_SEPARATOR = /[:,\p{Dash}\p{Close_Punctuation}]$/u
const ACKNOWLEDGMENT = /\b(?:thank(?:s|\s+you)|kudos|cheers|bravo|merci)\b/gi
const REACTION = /^[^\p{Sentence_Terminal}]*[!?\p{Extended_Pictographic}]/u
const HAS_CONTINUATION = /^\s+\p{L}/u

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

// A field label stands on its own. An embedded reference to email may
// describe a feature, so require a domain in the same phrase as well.
function introducesAddress(clause: string, suffix: string): boolean {
  if (CONTACT_FIELD.test(clause)) return true
  const label = [...clause.matchAll(EMAIL_LABEL)].at(-1)
  if (!label) return false
  if (label.index === 0 || LABEL_SEPARATOR.test(clause)) return true
  return !clause.includes(',', label.index) && mailSuffixKind(suffix) !== 'unknown'
}

// An acknowledgment can address the handle directly, or introduce a
// longer message. A separator before the mailbox ends that context.
type Acknowledgment = 'direct' | 'samePhrase' | 'earlierPhrase' | 'none'

function acknowledgment(clause: string, local: string): Acknowledgment {
  const lead = clause + ' ' + local
  const match = [...lead.matchAll(ACKNOWLEDGMENT)].at(-1)
  if (!match) return 'none'
  if (match.index + match[0].length === lead.length) return 'direct'
  if (LABEL_SEPARATOR.test(clause)) return 'none'
  return clause.includes(',', match.index) ? 'earlierPhrase' : 'samePhrase'
}

// Some registered domains also start ordinary sentences ("It", "Wow").
// A standalone mailbox must remain private regardless of trailing prose.
function isReply(
  kind: 'ambiguous' | 'otherTld',
  thanks: Acknowledgment,
  continuation: string,
): boolean {
  if (thanks === 'none') return false
  if (kind === 'ambiguous') return thanks === 'direct' && HAS_CONTINUATION.test(continuation)
  if (thanks === 'earlierPhrase') return HAS_CONTINUATION.test(continuation) && REACTION.test(continuation)
  return true
}

type SpacedEmail = 'address' | 'mention' | 'possibleLink'

// Only "word @handle. word" needs disambiguation. Without a contact cue
// or a domain, the second word can be a reply in any language.
function classifySpacedEmail(clause: string, head: string, suffix: string, following: string): SpacedEmail {
  const kind = mailSuffixKind(suffix)
  const local = PLAIN_MENTION.exec(head)?.[1]
  if (!local || kind === 'known') return 'address'
  if (!/[a-z]/i.test(suffix) || following.startsWith('://', suffix.length)) return 'mention'

  if (suffix.includes('.')) {
    const direct = acknowledgment(clause, local) === 'direct'
    return direct || following[suffix.length] === '/' ? 'possibleLink' : 'address'
  }
  if (kind === 'unknown') return 'mention'

  const thanks = acknowledgment(clause, local)
  return isReply(kind, thanks, following.slice(suffix.length)) ? 'mention' : 'address'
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
  const clause = full.slice(0, head.index).trimEnd().split(CLAUSE_BOUNDARY).at(-1)?.trimStart() ?? ''
  const suffixStart = head.index + head[0].length
  const suffixEnd = suffixStart + suffix.length
  if (introducesAddress(clause, suffix)) return true

  const clipped = suffixStart < visible.length && visible.length < suffixEnd
  if (clipped && isVisibleMailSuffix(visible.slice(suffixStart))) return true

  const following = full.slice(suffixStart)
  const kind = classifySpacedEmail(clause, head[0], suffix, following)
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
