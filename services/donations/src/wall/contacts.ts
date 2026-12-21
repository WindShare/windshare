// Look ahead for the rest of the domain without consuming it. In
// "Thanks @Alice. bob@example.org", bob starts the next address.
const EMAIL_HEAD = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*(?=([a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*))/gi
const MENTION_END = /\s@[a-z0-9-]+[.。]\s+$/i
const DIRECT_THANKS = /(?:^|\s)thank(?:s|\s+you)$/i
const SENTENCE_START = /^[A-Z][a-z]{3,}(?:[.!?]|\s+[a-zA-Z])/
const THANKS_FOLLOWUP = /^(?:[a-z]{4,}\b|[a-z]+\s+[a-z]+[!?])/i

// Only allow separators at group boundaries to avoid joining unrelated digits.
const MOBILE_SEPARATOR = String.raw`\s*(?:[.\p{Dash}]\s*)?`
const MAINLAND_MOBILE = new RegExp(
  String.raw`(?<!\d)(?:\+86${MOBILE_SEPARATOR})?1[3-9]\d(?:${MOBILE_SEPARATOR}\d{4}){2}(?!\d)`,
  'u',
)

export function containsMobile(visible: string, full: string): boolean {
  if (MAINLAND_MOBILE.test(visible)) return true
  if (visible === full) return false
  const start = full.search(MAINLAND_MOBILE)
  return start >= 0 && start < visible.length
}

// A handle followed by prose resembles a spaced address. Require positive
// sentence evidence so an unfamiliar or short suffix alone still goes to review.
function isProse(text: string, head: RegExpExecArray): boolean {
  const following = text.slice(head.index + head[0].length)
  if (SENTENCE_START.test(following)) return true
  const handleStart = head.index + head[0].indexOf('@')
  return DIRECT_THANKS.test(text.slice(0, handleStart).trimEnd()) && THANKS_FOLLOWUP.test(following)
}

export function inspectEmails(visible: string, full: string) {
  if (!full.includes('@')) return { hasEmail: false, outsideEmails: visible }

  let hasEmail = false
  let outsideEmails = ''
  let cursor = 0
  for (const head of full.matchAll(EMAIL_HEAD)) {
    // Keep evidence from a clipped address, but never scan hidden text for links.
    if (head.index >= visible.length) break
    const suffix = head[1]
    if (!suffix) continue
    const suffixStart = head.index + head[0].length
    const end = suffixStart + suffix.length
    const afterHandle = MENTION_END.test(head[0])
    // A dotted suffix can be a multi-label email or a separate link. Retain
    // contact evidence even when the visible prefix cuts off the link.
    const separateLink = afterHandle && (suffix.includes('.') || full.startsWith('://', end))
    if (afterHandle && !separateLink && isProse(full, head)) continue

    hasEmail = true
    outsideEmails += visible.slice(cursor, head.index) + ' '
    cursor = separateLink ? suffixStart : end
  }
  return { hasEmail, outsideEmails: outsideEmails + visible.slice(cursor) }
}
