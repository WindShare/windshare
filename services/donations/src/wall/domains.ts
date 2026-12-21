// Software identifiers often end in .NET or .IO. A host needs more evidence
// in that case, while the same suffix after an @ already suggests an address.
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly',
  'online', 'org', 'shop', 'site', 'top', 'uk', 'vip', 'xyz',
])
const SOFTWARE_SUFFIXES = ['app', 'dev', 'io', 'net']
const AMBIGUOUS_SUFFIXES = new Set([...SOFTWARE_SUFFIXES, 'me'])

export function hostSuffixKind(label: string): 'bare' | 'ambiguous' | 'unknown' {
  const suffix = label.toLowerCase()
  if (BARE_SUFFIXES.has(suffix)) return 'bare'
  if (AMBIGUOUS_SUFFIXES.has(suffix)) return 'ambiguous'
  return 'unknown'
}

// A spaced address can warrant review without making every matching nickname a link.
const MAIL_SUFFIXES = new Set([
  ...SOFTWARE_SUFFIXES, 'ai', 'cloud', 'de', 'edu', 'education', 'fr', 'gov', 'jp', 'ru', 'tech',
])

// These suffixes can also open a reply. Only a conversation on both sides
// of the handle can disambiguate them. They don't establish a bare link.
const AMBIGUOUS_MAIL_SUFFIXES = new Set(['art', 'live', 'me', 'us'])

export function mailSuffixKind(label: string): 'known' | 'ambiguous' | 'unknown' {
  const suffix = label.toLowerCase()
  if (BARE_SUFFIXES.has(suffix) || MAIL_SUFFIXES.has(suffix)) return 'known'
  return AMBIGUOUS_MAIL_SUFFIXES.has(suffix) ? 'ambiguous' : 'unknown'
}
