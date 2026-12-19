// Joiners and variation selectors affect rendering. Ignore them only for comparisons,
// before NFKC so an intervening character cannot block composition of adjacent marks.
const DEFAULT_IGNORABLES = /\p{Default_Ignorable_Code_Point}/gu

export function normalizeWallTextForMatching(value: string): string {
  return value.replace(DEFAULT_IGNORABLES, '').normalize('NFKC').trim()
}

const LINK_PREFIX = /(?:https?|ftp):\/\/|(?<![\w.@-])www\.[a-z0-9-]/i
// Whole hosts only, leaving email domains and their subdomains to the contact check.
const BARE_HOST = /(?<![\w.@-])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
// Conservative by design. Dotted names, filenames and package names are common here.
const BARE_HOST_SUFFIXES = new Set([
  'app', 'biz', 'cc', 'cn', 'co', 'com', 'dev', 'gg', 'info', 'io', 'link',
  'ly', 'me', 'net', 'online', 'org', 'shop', 'site', 'top', 'vip', 'xyz',
])
const EMAIL_PATTERN = /[a-z0-9._%+-]{1,64}@[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})+/i
const MAINLAND_MOBILE_PATTERN = /(?<!\d)1[3-9]\d(?:[\s-]?\d{4}){2}(?!\d)/

function containsExternalLinkSignal(value: string): boolean {
  if (LINK_PREFIX.test(value)) return true
  for (const [, suffix] of value.matchAll(BARE_HOST)) {
    if (suffix && BARE_HOST_SUFFIXES.has(suffix.toLowerCase())) return true
  }
  return false
}

function containsContactPii(value: string): boolean {
  return EMAIL_PATTERN.test(value) || MAINLAND_MOBILE_PATTERN.test(value)
}

export function wallTextReviewReason(
  displayName: string | null,
  message: string | null,
): 'url_detected' | 'pii_detected' | null {
  // Preserve link priority across fields without matching text across the field boundary.
  const fields = [displayName, message].map(value => normalizeWallTextForMatching(value ?? ''))
  if (fields.some(containsExternalLinkSignal)) return 'url_detected'
  if (fields.some(containsContactPii)) return 'pii_detected'
  return null
}
