export type SignOutGuard = 'none' | 'generating_codes' | 'unsaved_codes'
export type SignOutConfirmationReason = Exclude<SignOutGuard, 'none'>

export interface SignOutGuardInput {
  readonly generatingCodes: boolean
  readonly hasUnsavedCodes: boolean
}

export interface ManualSignOutOptions {
  readonly isSigningOut: () => boolean
  readonly isGeneratingCodes: () => boolean
  readonly hasUnsavedCodes: () => boolean
  readonly confirm: (reason: SignOutConfirmationReason) => boolean
  readonly beginSignOut: () => void
  readonly logout: () => Promise<void>
  readonly finishSignOut: () => void
}

export function resolveSignOutGuard(input: SignOutGuardInput): SignOutGuard {
  if (input.generatingCodes) return 'generating_codes'
  if (input.hasUnsavedCodes) return 'unsaved_codes'
  return 'none'
}

/**
 * Guards manual sign-out against abandoning an in-flight one-time code generation or
 * discarding unsaved plaintext codes, and commits teardown synchronously before awaiting
 * POST /logout so late 201 code responses cannot repopulate the workspace mid-sign-out.
 */
export async function performManualSignOut(options: ManualSignOutOptions): Promise<boolean> {
  if (options.isSigningOut()) return false
  const guard = resolveSignOutGuard({
    generatingCodes: options.isGeneratingCodes(),
    hasUnsavedCodes: options.hasUnsavedCodes(),
  })
  if (guard !== 'none' && !options.confirm(guard)) {
    return false
  }
  options.beginSignOut()
  try {
    await options.logout()
  } finally {
    options.finishSignOut()
  }
  return true
}
