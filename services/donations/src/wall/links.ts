const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|discord\.gg|wa\.me|bit\.ly|tinyurl\.com)(?![\w@-]|\.\w)/i

// Punctuation can introduce a link, including an ellipsis folded to three dots.
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly', 'net',
  'online', 'org', 'shop', 'site', 'top', 'vip', 'xyz',
])
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me'])
const TECHNOLOGY_NAMES = new Set([
  'ado.net', 'asp.net', 'paint.net', 'system.net', 'vb.net', 'socket.io', 'node.js', 'vue.js',
])
const URL_CONTINUATION = /^(?:\/|[?#][\w%.-]|:\d)/
const APPLICATIONS_DIRECTORY = /\/applications\/\S*$/i
const BUNDLE_CONTENTS = /^\/Contents(?:\/|\s|$)/
const NEXT_DOTTED_TERM = /^\/([a-z0-9-]+\.[a-z]+)(?![\w-]|\.\w)/i

export function containsExplicitLink(text: string): boolean {
  return LINK_PREFIX.test(text) || SHORT_LINK.test(text)
}

function hasLinkContext(host: string, suffix: string, following: string): boolean {
  const technology = TECHNOLOGY_NAMES.has(host)
  const ambiguous = AMBIGUOUS_SUFFIXES.has(suffix) || (suffix === 'net' && technology)
  if (!ambiguous) return BARE_SUFFIXES.has(suffix)
  // A slash between two known technologies often separates items in a list.
  if (technology) {
    const nextTerm = NEXT_DOTTED_TERM.exec(following)?.[1]
    if (nextTerm && TECHNOLOGY_NAMES.has(nextTerm.toLowerCase())) return false
  }
  return host.indexOf('.') !== host.lastIndexOf('.') || URL_CONTINUATION.test(following)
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
