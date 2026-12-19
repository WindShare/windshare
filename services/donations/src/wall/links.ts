const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|discord\.gg|wa\.me|bit\.ly|tinyurl\.com)(?![\w@-]|\.\w)/i

// Punctuation can introduce a link, including an ellipsis folded to three dots.
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly', 'net',
  'online', 'org', 'shop', 'site', 'top', 'vip', 'xyz',
])
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me'])
// Only names that collide with a reviewed host need disambiguation. A list
// separator can introduce any technology, including ones we have never seen.
const SOFTWARE_HOSTS = new Set([
  'ado.net', 'asp.net', 'json.net', 'ml.net', 'paint.net', 'system.net', 'vb.net', 'socket.io',
])
const URL_DETAILS = /^(?:[?#][\w%.-]|:\d)/
// C#, F# and C++ can follow any ambiguous name. A trailing # is not a fragment.
const LANGUAGE_TERM = /^\/\s*[a-z](?:#|\+\+)\d*(?![\w?#%+-])/i
// A slash-separated list can have several items. Prefer publication unless
// the path carries web-specific evidence independent of the separators.
const WEB_PATH_SIGNALS = [
  /^\/(?:docs|download)\b/i,
  /^\/v\d+\//i,
  /^\/[^\s?#]*\.html?\b/i,
  /^\/[^\s?#]*[?#][\w%]/,
]
const APPLICATIONS_DIRECTORY = /\/applications\/\S*$/i
const BUNDLE_CONTENTS = /^\/Contents(?:\/|\s|$)/

export function containsExplicitLink(text: string): boolean {
  return LINK_PREFIX.test(text) || SHORT_LINK.test(text)
}

function hasLinkContext(host: string, suffix: string, following: string): boolean {
  const software = SOFTWARE_HOSTS.has(host)
  if (!software && !AMBIGUOUS_SUFFIXES.has(suffix)) return BARE_SUFFIXES.has(suffix)
  if (host.indexOf('.') !== host.lastIndexOf('.') || URL_DETAILS.test(following)) return true
  if (!following.startsWith('/') || LANGUAGE_TERM.test(following)) return false
  return !software || WEB_PATH_SIGNALS.some(pattern => pattern.test(following))
}

export function containsLikelyHost(text: string): boolean {
  for (const match of text.matchAll(HOST)) {
    const [host, suffix] = match
    if (!suffix) continue
    const following = text.slice(match.index + host.length)
    const ending = suffix.toLowerCase()
    // An absolute path remains recognizable even when the display limit cuts off /Contents.
    if (ending === 'app') {
      if (BUNDLE_CONTENTS.test(following) || APPLICATIONS_DIRECTORY.test(text.slice(0, match.index))) continue
    }
    if (hasLinkContext(host.toLowerCase(), ending, following)) return true
  }
  return false
}
