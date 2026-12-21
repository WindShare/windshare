import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type PublicWallSubmission,
  type TextReviewReason,
} from '../model'
import { sanitizePlainText, truncateForDisplay } from '../sanitize'
import { containsLink, isKnownDomainSuffix } from './links'
import { foldWidth } from './text'

// Two labels establish contact evidence. Keep subsequent sentence punctuation
// outside the address so masking it can't hide an independent link.
const EMAIL_CANDIDATE = /[a-z0-9._%+-]{1,64}\s*@\s*[a-z0-9-]{1,63}\s*[.。]\s*[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*/gi
const WORD_AFTER_MENTION = /\s@[a-z0-9-]+[.。]\s+(\S+)$/i

// Only allow separators at group boundaries to avoid joining unrelated digits.
const MOBILE_SEPARATOR = String.raw`\s*(?:[.\p{Dash}]\s*)?`
const MAINLAND_MOBILE = new RegExp(
  String.raw`(?<!\d)(?:\+86${MOBILE_SEPARATOR})?1[3-9]\d(?:${MOBILE_SEPARATOR}\d{4}){2}(?!\d)`,
  'u',
)

// "Thanks @Alice. Great work!" resembles a spaced email. Leave prose and
// independent links visible, but keep contact evidence for a multi-label domain.
function maskEmail(candidate: string): string {
  const word = WORD_AFTER_MENTION.exec(candidate)?.[1]
  if (!word || isKnownDomainSuffix(word)) return ' '
  return word.includes('.') ? word : candidate
}

function reviewText(text: string): string {
  return foldWidth(text.replace(/\p{Default_Ignorable_Code_Point}/gu, ''))
}

function contactStartsInPrefix(text: string, prefixLength: number): boolean {
  const phone = text.search(MAINLAND_MOBILE)
  if (phone >= 0 && phone < prefixLength) return true
  for (const match of text.matchAll(EMAIL_CANDIDATE)) {
    if (match.index >= prefixLength) break
    if (maskEmail(match[0]) !== match[0]) return true
  }
  return false
}

function reviewField(full: string | null, display: string | null): TextReviewReason | null {
  if (full === null || display === null) return null
  const visible = reviewText(display)
  // A separate link takes priority over an email's own domain.
  const outsideEmails = visible.replace(EMAIL_CANDIDATE, maskEmail)
  if (containsLink(outsideEmails)) return 'url_detected'
  if (outsideEmails !== visible || MAINLAND_MOBILE.test(visible)) return 'pii_detected'

  // A clipped phone or email can expose most of a contact. Ignore anything
  // wholly beyond the cutoff, comparing offsets in the same normalized form.
  if (full !== display && contactStartsInPrefix(reviewText(full), visible.length)) return 'pii_detected'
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
