import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type PublicWallSubmission,
  type TextReviewReason,
} from '../model'
import { sanitizePlainText, truncateForDisplay } from '../sanitize'
import { containsMobile, inspectEmails } from './contacts'
import { containsLink } from './links'

const IGNORABLES = /\p{Default_Ignorable_Code_Point}/gu
const NUMBER_MARKER = /\p{Other_Number}/u

function preserveNumberMarkers(text: string): string {
  return text.replace(/[^\p{Other_Number}]+/gu, run => run.normalize('NFKC'))
}

function reviewField(full: string | null, display: string | null): TextReviewReason | null {
  if (full === null || display === null) return null
  const visible = display.replace(IGNORABLES, '')
  const text = full === display ? visible : full.replace(IGNORABLES, '')

  // Compatibility folding can expand or shrink text. Compare offsets only
  // between a prefix and a full field normalized the same way.
  const foldedVisible = visible.normalize('NFKC')
  const foldedText = text === visible ? foldedVisible : text.normalize('NFKC')
  const { hasEmail, outsideEmails } = inspectEmails(foldedVisible, foldedText)
  if (containsLink(outsideEmails)) return 'url_detected'
  if (hasEmail || containsMobile(foldedVisible, foldedText)) return 'pii_detected'

  // A list marker like ① can otherwise turn an adjacent phone into 12 digits.
  if (!NUMBER_MARKER.test(text)) return null
  const prefix = preserveNumberMarkers(visible)
  const originalMarkers = text === visible ? prefix : preserveNumberMarkers(text)
  return containsMobile(prefix, originalMarkers) ? 'pii_detected' : null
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
