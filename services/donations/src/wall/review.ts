import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type PublicWallSubmission,
  type TextReviewReason,
} from '../model'
import { sanitizePlainText, truncateForDisplay } from '../sanitize'
import { containsExplicitLink, containsLikelyHost } from './links'
import { stripDefaultIgnorables, stripJoinControls } from './text'

// Two domain labels establish contact evidence. Leave later Chinese sentence
// stops intact so masking the address cannot hide a separate link.
const EMAIL = /[a-z0-9._%+-]{1,64}@[a-z0-9-]{1,63}[.。][a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})*/gi

// Only allow separators at group boundaries to avoid joining unrelated digits.
const MOBILE_SEPARATOR = String.raw`\s*(?:\p{Dash}\s*)?`
const MAINLAND_MOBILE = new RegExp(
  String.raw`(?<!\d)(?:\+86${MOBILE_SEPARATOR})?1[3-9]\d(?:${MOBILE_SEPARATOR}\d{4}){2}(?!\d)`,
  'u',
)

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
  const email = text.search(EMAIL)
  return email >= 0 && email < prefixLength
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
  const outsideEmails = folded.replace(EMAIL, ' ')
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
