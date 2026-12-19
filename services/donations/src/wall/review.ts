import { stripDefaultIgnorables } from './text'

type TextReviewReason = 'url_detected' | 'pii_detected'

const EMAIL = /[a-z0-9._%+-]{1,64}@[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})+/gi
const MAINLAND_MOBILE = /(?<!\d)(?:\+86[\s-]?)?1[3-9]\d(?:[\s-]?\d{4}){2}(?!\d)/
const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|discord\.gg|wa\.me|bit\.ly|tinyurl\.com)(?![\w@-]|\.\w)/i

// Punctuation can introduce a link, including an ellipsis folded to three dots.
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly', 'net',
  'online', 'org', 'shop', 'site', 'top', 'vip', 'xyz',
])
// Names, app bundles and .NET identifiers need additional evidence of a URL.
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me'])
const DOT_NET_IDENTIFIER = /^[A-Z][A-Za-z0-9]*\.N(?:ET|et)$/
const URL_CONTINUATION = /^(?:\/|[?#][\w%.-]|:\d)/

function containsLikelyHost(text: string): boolean {
  for (const match of text.matchAll(HOST)) {
    const [host, suffix] = match
    if (!suffix) continue
    const lower = suffix.toLowerCase()
    if (AMBIGUOUS_SUFFIXES.has(lower) || DOT_NET_IDENTIFIER.test(host)) {
      if (host.indexOf('.') !== host.lastIndexOf('.')) return true
      if (URL_CONTINUATION.test(text.slice(match.index + host.length))) return true
    } else if (BARE_SUFFIXES.has(lower)) {
      return true
    }
  }
  return false
}

function reviewField(value: string): TextReviewReason | null {
  const joined = stripDefaultIgnorables(value)
  const folded = joined.normalize('NFKC')
  // Match email spans before inferring hosts, including mixed-width domains.
  // A separate link still takes priority over the contact.
  const outsideEmails = folded.replace(EMAIL, ' ')
  if (LINK_PREFIX.test(outsideEmails) || SHORT_LINK.test(outsideEmails) || containsLikelyHost(outsideEmails)) {
    return 'url_detected'
  }
  if (outsideEmails !== folded || MAINLAND_MOBILE.test(folded)) return 'pii_detected'
  if (value === folded) return null

  // Compatibility folding can erase boundaries, e.g. ① next to a phone number.
  // Preserve earlier signals and fold digits alone for mixed-width phone numbers.
  for (const original of new Set([value, joined])) {
    if (LINK_PREFIX.test(original) || SHORT_LINK.test(original)) return 'url_detected'
    if (MAINLAND_MOBILE.test(original) || original.search(EMAIL) !== -1) return 'pii_detected'
  }
  const digits = joined.replace(/[０-９]+/gu, run => run.normalize('NFKC'))
  return MAINLAND_MOBILE.test(digits) ? 'pii_detected' : null
}

export function wallTextReviewReason(
  displayName: string | null,
  message: string | null,
): TextReviewReason | null {
  const nameReason = displayName === null ? null : reviewField(displayName)
  if (nameReason === 'url_detected' || message === null) return nameReason
  return reviewField(message) ?? nameReason
}
