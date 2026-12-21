import { isKnownMailSuffix } from './domains'

// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const MAIL_LABEL = /(?:邮箱|e-?mail)\s*:?$/iu
const DIRECT_THANKS = /(?<![a-z0-9._%+-])thank(?:s|\s+you)$/i
const WORD_BEFORE_HANDLE = /^[a-z]+\s+@/i
const REPLY_SENTENCE = /^(\p{Script=Latin}+(?:(?:['’]|\s+)\p{Script=Latin}+)*)(?:[.!?。]|$)/u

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

type EmailEvidence = 'address' | 'ambiguous' | 'mention'

function followsThanks(visible: string, head: RegExpExecArray): boolean {
  const handleStart = head.index + head[0].indexOf('@')
  return handleStart < visible.length && DIRECT_THANKS.test(visible.slice(0, handleStart).trimEnd())
}

// The candidate suffix starts in Latin script. A switch to another script
// or a separate thank-you can follow an address without being part of it.
function hasVisibleReply(head: string, following: string): boolean {
  if (!WORD_BEFORE_HANDLE.test(head)) return false
  const reply = REPLY_SENTENCE.exec(following)?.[1]
  if (!reply) return false
  const thanks = DIRECT_THANKS.exec(reply)
  return thanks ? thanks.index === 0 : /\s/.test(reply)
}

// A clipped domain can itself end in a recognizable suffix. Extending the
// word outside the display limit must not erase that evidence.
function hasMailSuffix(visible: string, start: number, suffix: string): boolean {
  if (isKnownMailSuffix(suffix)) return true
  if (start >= visible.length || start + suffix.length <= visible.length) return false
  return isKnownMailSuffix(visible.slice(start))
}

function classifyEmail(visible: string, full: string, head: RegExpExecArray, suffix: string): EmailEvidence {
  if (!MENTION_END.test(head[0])) return 'address'

  const suffixStart = head.index + head[0].length
  const end = suffixStart + suffix.length
  const possibleLink = suffix.includes('.') || full.startsWith('://', end)
  if (MAIL_LABEL.test(visible.slice(0, head.index).trimEnd())) return possibleLink ? 'ambiguous' : 'address'

  // In "Thanks @Bob. me@example.org" the second address has its own
  // visibility boundary. Its local part is not a suffix of the mention.
  const thanked = followsThanks(visible, head)
  if (thanked && suffixStart >= visible.length && (possibleLink || full.slice(end).trimStart().startsWith('@'))) {
    return 'mention'
  }
  if (possibleLink) return 'ambiguous'

  if (hasMailSuffix(visible, suffixStart, suffix)) return 'address'

  return thanked || hasVisibleReply(head[0], visible.slice(suffixStart)) ? 'mention' : 'ambiguous'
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
    const kind = classifyEmail(visible, full, head, suffix)
    if (kind === 'mention') continue

    // After a possible handle the next word might be an independent link.
    // Keep it visible to link review while retaining the contact evidence.
    hasEmail = true
    outsideEmails += visible.slice(cursor, head.index) + ' '
    cursor = head.index + head[0].length + (kind === 'address' ? suffix.length : 0)
  }
  return { hasEmail, outsideEmails: outsideEmails + visible.slice(cursor) }
}
