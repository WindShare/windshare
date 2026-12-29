import punycode from 'punycode/punycode.js'

const PUNYCODE_PREFIX = 'xn--'
const NON_NUMERIC_SUFFIX = '.invalid'

export function isIPv4Literal(hostname: string): boolean {
  return /^\d+\.\d+\.\d+\.\d+$/u.test(hostname)
}

function validALabel(label: string): boolean {
  // Some URL runtimes accept invalid ASCII A-labels. Decode first so their
  // Unicode validation runs, then require the same authenticated host identity.
  try {
    const unicode = punycode.decode(label.slice(PUNYCODE_PREFIX.length))
    return new URL(`https://${unicode}`).hostname === label
  } catch {
    return false
  }
}

function validDNSName(hostname: string): boolean {
  const name = hostname.endsWith('.') ? hostname.slice(0, -1) : hostname
  if (name.length === 0 || name.length > 253) return false
  for (const label of name.split('.')) {
    if (
      label.length === 0 ||
      label.length > 63 ||
      label.startsWith('-') ||
      label.endsWith('-') ||
      (label.length > 3 && label.slice(2, 4) === '--' && !label.startsWith(PUNYCODE_PREFIX)) ||
      !/^[a-z0-9-]+$/u.test(label) ||
      (label.startsWith(PUNYCODE_PREFIX) && !validALabel(label))
    ) {
      return false
    }
  }
  return true
}

function canonicalIPv4Spelling(rawHost: string, address: string): boolean {
  if (rawHost === address) return true
  // Go compares dotted quads after IDNA. A nonnumeric last label lets the
  // browser apply IDNA without also expanding shorthand, octal or hex IPv4.
  const domain = new URL(`https://${rawHost}${NON_NUMERIC_SUFFIX}`).hostname
  return domain === address + NON_NUMERIC_SUFFIX
}

/** The caller validates protocol-specific delimiters before URL parsing discards them. */
export function canonicalNetworkHostname(rawAuthority: string, parsed: URL): string {
  const hostname = parsed.hostname
  if (hostname.startsWith('[')) {
    const mapped = /^\[::ffff:([a-f\d]+):([a-f\d]+)\]$/u.exec(hostname)
    if (!mapped) return hostname
    const high = Number.parseInt(mapped[1]!, 16), low = Number.parseInt(mapped[2]!, 16)
    return [high >>> 8, high & 255, low >>> 8, low & 255].join('.')
  }
  if (isIPv4Literal(hostname)) {
    const rawHost = rawAuthority.split(':', 1)[0]!
    if (!canonicalIPv4Spelling(rawHost, hostname)) throw new TypeError('Noncanonical IPv4 host')
  } else if (!validDNSName(hostname)) {
    throw new TypeError('Invalid DNS host')
  }
  return hostname
}
