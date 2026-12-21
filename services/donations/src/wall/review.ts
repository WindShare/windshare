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
const BETWEEN_MARKERS = /[^\p{Other_Number}\p{Letter_Number}\p{Other_Symbol}\p{Modifier_Letter}]+/gu

function foldAroundMarkers(text: string): string {
  return text.replace(BETWEEN_MARKERS, run => run.normalize('NFKC'))
}

function reviewText(visible: string, full: string): TextReviewReason | null {
  const { hasEmail, outsideEmails } = inspectEmails(visible, full)
  if (containsLink(outsideEmails)) return 'url_detected'
  return hasEmail || containsMobile(visible, full) ? 'pii_detected' : null
}

function reviewField(full: string | null, display: string | null): TextReviewReason | null {
  if (full === null || display === null) return null
  const visible = display.replace(IGNORABLES, '')
  const text = full === display ? visible : full.replace(IGNORABLES, '')

  // Compatibility folding can expand or shrink text. Compare offsets only
  // between a prefix and a full field normalized the same way.
  const foldedVisible = visible.normalize('NFKC')
  const foldedText = text === visible ? foldedVisible : text.normalize('NFKC')
  const reason = reviewText(foldedVisible, foldedText)

  // NFKC can join a marker to a phone or host (①t.me becomes 1t.me).
  // Retain those boundaries while still folding full-width text on either side.
  if (reason === 'url_detected' || foldedText === text) return reason
  const withMarkers = foldAroundMarkers(text)
  if (withMarkers === foldedText) return reason
  const prefix = visible === text ? withMarkers : foldAroundMarkers(visible)
  return reviewText(prefix, withMarkers) ?? reason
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
