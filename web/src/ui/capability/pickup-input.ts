const PICKUP_SUFFIX = /\/p\/?$/u
const CODE_LENGTH = 9

export function isPickupPage(pageUrl: string): boolean {
  return PICKUP_SUFFIX.test(new URL(pageUrl).pathname)
}

/** Build only from the current deployment. Query parameters and fragments never travel with a code. */
export function pickupPageUrl(pageUrl: string): string {
  const { origin, pathname } = new URL(pageUrl)
  return origin + pathname.replace(PICKUP_SUFFIX, '').replace(/\/$/u, '') + '/p'
}

export function pickupInput(input: string) {
  const digits = input.replaceAll(/[\s\p{Dash_Punctuation}−]/gu, '')
  if (!digits || /\D/u.test(digits)) return null
  return digits.length === CODE_LENGTH
    ? { kind: 'pickup', digits } as const
    : { kind: 'malformed-code' } as const
}
