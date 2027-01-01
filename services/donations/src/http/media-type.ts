const TOKEN_CHAR = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]$/

function isOws(code: number): boolean {
  return code === 0x20 || code === 0x09
}

function isQuotedChar(code: number): boolean {
  return code === 0x09 || (code >= 0x20 && code <= 0x7e) || (code >= 0x80 && code <= 0xff)
}

function skipOws(input: string, index: number): number {
  let cursor = index
  while (cursor < input.length && isOws(input.charCodeAt(cursor))) cursor += 1
  return cursor
}

function trimOws(input: string): string {
  const start = skipOws(input, 0)
  let end = input.length
  while (end > start && isOws(input.charCodeAt(end - 1))) end -= 1
  return input.slice(start, end)
}

function equalsAsciiIgnoreCase(left: string, right: string): boolean {
  if (left.length !== right.length) return false
  for (let i = 0; i < left.length; i += 1) {
    let a = left.charCodeAt(i)
    let b = right.charCodeAt(i)
    if (a >= 0x41 && a <= 0x5a) a += 0x20
    if (b >= 0x41 && b <= 0x5a) b += 0x20
    if (a !== b) return false
  }
  return true
}

function scanToken(input: string, start: number): number {
  let cursor = start
  while (cursor < input.length && TOKEN_CHAR.test(input[cursor] ?? '')) cursor += 1
  return cursor > start ? cursor : -1
}

function scanQuotedString(input: string, start: number): number {
  let cursor = start + 1
  while (cursor < input.length) {
    const char = input[cursor]
    if (char === '"') return cursor + 1
    if (char === '\\') cursor += 1
    if (cursor === input.length || !isQuotedChar(input.charCodeAt(cursor))) return -1
    cursor += 1
  }
  return -1
}

function scanParameter(input: string, start: number): number {
  const nameEnd = scanToken(input, start)
  if (nameEnd === -1 || input[nameEnd] !== '=') return -1
  const valueStart = nameEnd + 1
  if (input[valueStart] === '"') return scanQuotedString(input, valueStart)
  return scanToken(input, valueStart)
}

// Fetch joins repeated fields with commas. A comma is data only inside a quoted
// parameter, so the entire field must describe one media type (RFC 9110 §8.3).
export function matchesMediaType(raw: string | null, expectedMime: string): boolean {
  if (raw === null) return false
  const semi = raw.indexOf(';')
  const media = trimOws(semi === -1 ? raw : raw.slice(0, semi))
  if (!equalsAsciiIgnoreCase(media, expectedMime)) return false
  if (semi === -1) return true

  // RFC 9110 §5.6.6 permits empty slots, but a named parameter needs a value.
  let cursor = semi
  while (cursor < raw.length) {
    if (raw[cursor] !== ';') return false
    cursor = skipOws(raw, cursor + 1)
    if (cursor >= raw.length || raw[cursor] === ';') continue
    cursor = scanParameter(raw, cursor)
    if (cursor === -1) return false
    cursor = skipOws(raw, cursor)
  }
  return true
}
