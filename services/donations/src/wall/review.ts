import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type PublicWallSubmission,
  type TextReviewReason,
} from '../model'
import { sanitizePlainText, truncateForDisplay } from '../sanitize'
import { containsExplicitLink, containsLikelyHost, isKnownDomainSuffix } from './links'
import { stripDefaultIgnorables, stripJoinControls } from './text'

// Two labels establish contact evidence. Keep subsequent sentence punctuation
// outside the address so masking it can't hide an independent link.
const EMAIL_CANDIDATE = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*/gi
const WORD_AFTER_MENTION = /\s@[a-z0-9-]+[.。]\s+(\S+)$/i
const SENTENCE_START = /^[A-Z][a-z]*(?:\s+[a-zA-Z]|[!?])/
const SENTENCE_END = /^[a-z]+(?:\s+[a-z]+)+[!?]/i

// Only allow separators at group boundaries to avoid joining unrelated digits.
const MOBILE_SEPARATOR = String.raw`\s*(?:[.\p{Dash}]\s*)?`
const MAINLAND_MOBILE = new RegExp(
  String.raw`(?<!\d)(?:\+86${MOBILE_SEPARATOR})?1[3-9]\d(?:${MOBILE_SEPARATOR}\d{4}){2}(?!\d)`,
  'u',
)

// "Thanks @Alice. Great work!" has the same separators as a spaced email.
// Only disambiguate this mention shape. A known suffix still outweighs prose.
function maskEmail(candidate: string, start: number, text: string): string {
  const word = WORD_AFTER_MENTION.exec(candidate)?.[1]
  if (!word || isKnownDomainSuffix(word)) return ' '

  // A following host can also be the tail of a multi-label email. Preserve it
  // for link detection without losing contact evidence if the field was clipped.
  const wordStart = start + candidate.length - word.length
  if (word.includes('.') || text.startsWith('://', start + candidate.length)) return ` ${word}`
  const sentence = text.slice(wordStart)
  return SENTENCE_START.test(sentence) || SENTENCE_END.test(sentence) ? candidate : ' '
}

function foldText(text: string): string {
  return stripDefaultIgnorables(text).normalize('NFKC')
}

function foldDigits(text: string): string {
  return stripDefaultIgnorables(text).replace(/[０-９]+/gu, run => run.normalize('NFKC'))
}

// A contact that starts in the visible prefix can lose its last digit or domain
// at the cutoff. A contact wholly outside the prefix cannot be made public.
function contactStartsInPrefix(text: string, prefixLength: number): boolean {
  const phone = text.search(MAINLAND_MOBILE)
  if (phone >= 0 && phone < prefixLength) return true
  if (!text.includes('@')) return false
  for (const match of text.matchAll(EMAIL_CANDIDATE)) {
    if (match.index >= prefixLength) break
    if (maskEmail(match[0], match.index, text) !== match[0]) return true
  }
  return false
}

const REVIEW_FORMS = [
  (text: string) => text,
  stripJoinControls,
  stripDefaultIgnorables,
  foldDigits,
  foldText,
]

function reviewField(full: string | null, display: string | null): TextReviewReason | null {
  if (full === null || display === null) return null

  const folded = foldText(display)
  // An email domain alone is not a link. A separate link still takes priority.
  const outsideEmails = folded.replace(EMAIL_CANDIDATE, maskEmail)
  if (containsExplicitLink(outsideEmails) || containsLikelyHost(outsideEmails)) return 'url_detected'
  if (outsideEmails !== folded || MAINLAND_MOBILE.test(folded)) return 'pii_detected'
  const clipped = full !== display
  if (!clipped && display === folded) return null

  // Folding can erase boundaries (e.g. ① before a phone number). Compare offsets
  // only within the same representation because NFKC can also expand characters.
  for (const normalize of REVIEW_FORMS) {
    const prefix = normalize(display)
    if (!clipped && prefix === folded) continue
    if (containsExplicitLink(prefix)) return 'url_detected'
    const text = clipped ? normalize(full) : prefix
    if (contactStartsInPrefix(text, prefix.length)) return 'pii_detected'
  }
  return null
}

export function preparePublicSubmission(
  rawDisplayName: string | null,
  rawMessage: string | null,
): PublicWallSubmission {
  const name = sanitizePlainText(rawDisplayName)
  const note = sanitizePlainText(rawMessage)
  const displayName = truncateForDisplay(name, MAX_DISPLAY_NAME_CODEPOINTS)
  const message = truncateForDisplay(note, MAX_MESSAGE_CODEPOINTS)
  const nameReason = reviewField(name, displayName)
  // The visible prefix alone cannot reproduce a review that used the clipped suffix.
  const submission: Readonly<PublicWallSubmission> = {
    kind: 'public',
    displayName,
    message,
    reviewReason: nameReason === 'url_detected' ? nameReason : reviewField(note, message) ?? nameReason,
  }
  return Object.freeze(submission) as PublicWallSubmission
}
