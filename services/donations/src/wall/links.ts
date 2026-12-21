import { hostSuffixKind } from './domains'

const LINK_PREFIX = /(?:https?|ftp):\/\/|\bwww\.[a-z0-9-]/i
const SHORT_LINK = /\b(?:t\.me|telegram\.me|wa\.me)(?![\w@-]|\.\w)/i
const HOST = /(?<![\w@])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,63})(?![\w@-]|\.\w)/gi
const PORT_OR_QUERY = /^(?::\d|(?:\/[^\s?]*)?\?[^\s?#=]+=)/
// A slash can separate technologies like Socket.IO/Node.js. Web pages,
// documents and downloadable packages give stronger evidence of a link.
const FILE_PATH = /^\/[^\s?#]*\.(?:html?|pdf|zip|7z|rar|tar|gz|xz|exe|msi|dmg|pkg|apk|deb|rpm|appimage)\b/i

export function containsLink(text: string): boolean {
  if (LINK_PREFIX.test(text) || SHORT_LINK.test(text)) return true
  for (const match of text.matchAll(HOST)) {
    const [host, suffix] = match
    if (!suffix) continue
    const kind = hostSuffixKind(suffix)
    if (kind === 'bare') return true
    const tail = text.slice(match.index + host.length)
    if (FILE_PATH.test(tail)) return true
    if (kind !== 'ambiguous') continue
    if (host.indexOf('.') !== host.lastIndexOf('.') || PORT_OR_QUERY.test(tail)) return true
  }
  return false
}
