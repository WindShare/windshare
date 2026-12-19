const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|discord\.gg|wa\.me|bit\.ly|tinyurl\.com)(?![\w@-]|\.\w)/i

// Punctuation can introduce a link, including an ellipsis folded to three dots.
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly',
  'online', 'org', 'shop', 'site', 'top', 'vip', 'xyz',
])
// Names and software identifiers can look exactly like these domains. Require
// evidence of a URL regardless of the spelling or popularity of the name.
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me', 'net'])
const PORT = /^:\d/
const URL_TAIL = /^[/?#]\S*/
// A standalone letter can carry a language suffix (C#12) after any separator.
// Keep fragments on longer words (api#12) and named fragments (C#invite) intact.
const LANGUAGE_SUFFIX = /(?<=\b[a-z])#\d*(?![\w%-])/gi
const URL_SIGNALS = [
  // Width folding turns a prose question into '?'. Require an assignment or percent escape.
  /\?[^?#]*(?:=|%[\da-f]{2})/i,
  /#[\w%.-]/,
  /^\/(?:docs|download|assets|static)\b/i,
  /^\/v\d+\//i,
  /^\/[^\s?#]*\.(?:html?|php|css|pdf|zip|png|jpe?g|svg)\b/i,
  // A web entry point is stronger evidence than a .js suffix shared by frameworks.
  /^\/(?:index|main|script|bundle)(?:\.min)?\.[cm]?js\b/i,
]
const APPLICATIONS_DIRECTORY = /\/applications\/\S*$/i
const BUNDLE_CONTENTS = /^\/Contents(?:\/|\s|$)/

export function isKnownDomainSuffix(label: string): boolean {
  const suffix = label.toLowerCase()
  return BARE_SUFFIXES.has(suffix) || AMBIGUOUS_SUFFIXES.has(suffix)
}

export function containsExplicitLink(text: string): boolean {
  return LINK_PREFIX.test(text) || SHORT_LINK.test(text)
}

function hasLinkContext(host: string, suffix: string, following: string): boolean {
  if (BARE_SUFFIXES.has(suffix)) return true
  if (!AMBIGUOUS_SUFFIXES.has(suffix)) return false
  if (host.indexOf('.') !== host.lastIndexOf('.') || PORT.test(following)) return true

  const tail = URL_TAIL.exec(following)?.[0]
  if (!tail) return false
  // Only the suffix is ambiguous. The same tail can still contain a web path, query or fragment.
  const candidate = tail.replace(LANGUAGE_SUFFIX, '')
  return URL_SIGNALS.some(pattern => pattern.test(candidate))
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
    if (hasLinkContext(host, ending, following)) return true
  }
  return false
}
