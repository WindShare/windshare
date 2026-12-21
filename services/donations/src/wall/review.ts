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

function reviewForms(visible: string, full: string) {
  // Compatibility folding can expand or shrink text. Compare offsets only
  // between a prefix and a full field normalized the same way.
  const foldedVisible = visible.normalize('NFKC')
  const foldedFull = visible === full ? foldedVisible : full.normalize('NFKC')
  const forms = [{ visible: foldedVisible, full: foldedFull }]

  // NFKC can join a marker to a phone or host (①t.me becomes 1t.me).
  if (foldedFull === full) return forms
  const withMarkers = foldAroundMarkers(full)
  if (withMarkers !== foldedFull) {
    const prefix = visible === full ? withMarkers : foldAroundMarkers(visible)
    forms.push({ visible: prefix, full: withMarkers })
  }
  return forms
}

function reviewField(full: string | null, display: string | null): TextReviewReason | null {
  if (full === null || display === null) return null
  const visible = display.replace(IGNORABLES, '')
  const text = full === display ? visible : full.replace(IGNORABLES, '')
  const addressForms = reviewForms(visible, text)
  let hasEmail = false
  for (const form of addressForms) {
    const email = inspectEmails(form.visible, form.full)
    if (containsLink(email.outsideEmails)) return 'url_detected'
    hasEmail ||= email.hasEmail
  }
  if (hasEmail) return 'pii_detected'

  // Only phones need boundaries that removing formatting marks would erase.
  const mobileForms = text === full ? addressForms : reviewForms(display, full)
  return mobileForms.some(form => containsMobile(form.visible, form.full)) ? 'pii_detected' : null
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
