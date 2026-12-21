const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|wa\.me)(?![\w@-]|\.\w)/i
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly',
  'online', 'org', 'shop', 'site', 'top', 'uk', 'vip', 'xyz',
])
// Slashes and fragments are common in software names and technical discussions.
// For ambiguous domains require a subdomain, port or explicit query parameter.
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me', 'net'])
const PORT_OR_QUERY = /^(?::\d|(?:\/[^\s?]*)?\?[^\s?#=]+=)/

export function isKnownDomainSuffix(label: string): boolean {
  const suffix = label.toLowerCase()
  return BARE_SUFFIXES.has(suffix) || AMBIGUOUS_SUFFIXES.has(suffix)
}

export function containsLink(text: string): boolean {
  if (LINK_PREFIX.test(text) || SHORT_LINK.test(text)) return true
  for (const match of text.matchAll(HOST)) {
    const [host, suffix] = match
    if (!suffix) continue
    const ending = suffix.toLowerCase()
    if (BARE_SUFFIXES.has(ending)) return true
    if (!AMBIGUOUS_SUFFIXES.has(ending)) continue
    if (host.indexOf('.') !== host.lastIndexOf('.')) return true
    if (PORT_OR_QUERY.test(text.slice(match.index + host.length))) return true
  }
  return false
}
