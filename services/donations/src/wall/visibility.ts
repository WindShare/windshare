import type { DonationConfig, WallVisibility } from '../model'
import { wallTextReviewReason } from './review'

export interface VisibilityClassificationInput {
  readonly amountMinor: number
  readonly currency: string
  readonly displayName: string | null
  readonly message: string | null
  readonly isPublic: boolean
  readonly config: DonationConfig
}

function isBelowAutomaticThreshold(
  currency: string,
  amountMinor: number,
  config: DonationConfig,
): boolean {
  if (currency === 'CNY') return amountMinor < config.minPublicCnyMinor
  if (currency === 'USD') return amountMinor < config.minPublicUsdMinor
  return false
}

export function determineInitialVisibility(input: VisibilityClassificationInput): WallVisibility {
  if (!input.isPublic) {
    return { kind: 'private_donor' }
  }
  if (input.currency !== 'CNY' && input.currency !== 'USD') {
    return { kind: 'pending_review', reason: 'unsupported_currency' }
  }
  if (isBelowAutomaticThreshold(input.currency, input.amountMinor, input.config)) {
    return { kind: 'below_threshold' }
  }
  const reason = wallTextReviewReason(input.displayName, input.message)
  if (reason !== null) return { kind: 'pending_review', reason }
  if (input.config.requireManualReview) {
    return { kind: 'pending_review', reason: 'moderation_mode' }
  }
  return { kind: 'published' }
}
