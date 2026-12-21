import tlds from 'tlds'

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

// Words like "wow" and "it" are also top-level domains. Only use this
// weaker evidence for complete suffixes in a possible address.
const ROOT_LABELS = new Set(tlds)
export type MailSuffix = 'known' | 'ambiguous' | 'otherTld' | 'unknown'

export function mailSuffixKind(label: string): MailSuffix {
  const suffix = label.toLowerCase()
  if (BARE_SUFFIXES.has(suffix) || MAIL_SUFFIXES.has(suffix)) return 'known'
  if (AMBIGUOUS_MAIL_SUFFIXES.has(suffix)) return 'ambiguous'
  const rootLabel = suffix.slice(suffix.lastIndexOf('.') + 1)
  return ROOT_LABELS.has(rootLabel) ? 'otherTld' : 'unknown'
}
