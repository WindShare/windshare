const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|wa\.me)(?![\w@-]|\.\w)/i
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const BARE_SUFFIXES = new Set([
  'biz', 'cc', 'cn', 'co', 'com', 'gg', 'info', 'link', 'ly',
  'online', 'org', 'shop', 'site', 'top', 'uk', 'vip', 'xyz',
])
// A slash alone can separate two technologies. Limit file evidence to
// documents, archives and installers so names like Socket.IO/Node.js stay public.
const AMBIGUOUS_SUFFIXES = new Set(['app', 'dev', 'io', 'me', 'net'])
const PORT_OR_QUERY = /^(?::\d|(?:\/[^\s?]*)?\?[^\s?#=]+=)/
const DOWNLOAD_PATH = /^\/[^\s?#]*\.(?:pdf|zip|7z|rar|tar|gz|xz|exe|msi|dmg|pkg|apk|deb|rpm|appimage)\b/i

export function containsLink(text: string): boolean {
  if (LINK_PREFIX.test(text) || SHORT_LINK.test(text)) return true
  for (const match of text.matchAll(HOST)) {
    const [host, suffix] = match
    if (!suffix) continue
    const ending = suffix.toLowerCase()
    if (BARE_SUFFIXES.has(ending)) return true
    const tail = text.slice(match.index + host.length)
    if (DOWNLOAD_PATH.test(tail)) return true
    if (!AMBIGUOUS_SUFFIXES.has(ending)) continue
    if (host.indexOf('.') !== host.lastIndexOf('.') || PORT_OR_QUERY.test(tail)) return true
  }
  return false
}
