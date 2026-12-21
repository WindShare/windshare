import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  type CryptoCheckoutIntent,
  type PublicWallSubmission,
  type TextReviewReason,
} from '../model'
import { prepareDisplayField } from '../sanitize'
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

type DisplayField = ReturnType<typeof prepareDisplayField>

function reviewField(field: DisplayField): TextReviewReason | null {
  if (field === null || field.visible === null) return null
  const { full, visible: display, source, prefix } = field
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
  const mobileForms = text === source ? addressForms : reviewForms(prefix, source)
  return mobileForms.some(form => containsMobile(form.visible, form.full)) ? 'pii_detected' : null
}

function reviewedText(
  displayName: string | null,
  message: string | null,
  reviewReason: TextReviewReason | null,
): PublicWallSubmission {
  return Object.freeze({ kind: 'public', displayName, message, reviewReason }) as PublicWallSubmission
}

function reviewSubmission(name: DisplayField, note: DisplayField): PublicWallSubmission {
  const nameReason = reviewField(name)
  const reason = nameReason === 'url_detected' ? nameReason : reviewField(note) ?? nameReason
  return reviewedText(name?.visible ?? null, note?.visible ?? null, reason)
}

// Recheck against the current rules without losing evidence that display cleanup erased.
export function restoreCheckoutSubmission(intent: CryptoCheckoutIntent | null): PublicWallSubmission {
  const current = preparePublicSubmission(intent?.displayName ?? null, intent?.message ?? null)
  if (!intent?.reviewReason || current.reviewReason !== null) return current
  return reviewedText(current.displayName, current.message, intent.reviewReason)
}

// Checkout can reject overlong text before payment. Provider callbacks must instead
// keep the paid donation and review any evidence left in its visible prefix.
export function prepareCheckoutSubmission(rawName: unknown = null, rawMessage: unknown = null): PublicWallSubmission | null {
  if (rawName !== null && typeof rawName !== 'string') return null
  if (rawMessage !== null && typeof rawMessage !== 'string') return null
  const name = prepareDisplayField(rawName, MAX_DISPLAY_NAME_CODEPOINTS)
  const note = prepareDisplayField(rawMessage, MAX_MESSAGE_CODEPOINTS)
  if (name?.full !== name?.visible || note?.full !== note?.visible) return null
  return reviewSubmission(name, note)
}

export function preparePublicSubmission(
  rawDisplayName: string | null,
  rawMessage: string | null,
): PublicWallSubmission {
  return reviewSubmission(
    prepareDisplayField(rawDisplayName, MAX_DISPLAY_NAME_CODEPOINTS),
    prepareDisplayField(rawMessage, MAX_MESSAGE_CODEPOINTS),
  )
}
