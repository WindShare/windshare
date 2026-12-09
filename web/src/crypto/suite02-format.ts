import { decodeBase64Url } from './bytes'

export const SUITE02 = 0x02
export const SUITE02_SHARE_ID_BYTES = 12
export const SUITE02_SHARE_ID_CHARACTERS = 16
export const SUITE02_READ_SECRET_BYTES = 16
export const SUITE02_PK_HASH_BYTES = 16
export const SUITE02_KEY_BYTES = 1 + SUITE02_READ_SECRET_BYTES + SUITE02_PK_HASH_BYTES
export const SUITE02_KEY_CHARACTERS = 44

export function isValidSuite02ShareIdSegment(segment: string): boolean {
  return (
    segment.length === SUITE02_SHARE_ID_CHARACTERS &&
    decodeBase64Url(segment)?.byteLength === SUITE02_SHARE_ID_BYTES
  )
}

export function isValidSuite02CapabilityKeyFormat(encoded: string): boolean {
  if (encoded.length !== SUITE02_KEY_CHARACTERS) return false
  const raw = decodeBase64Url(encoded)
  if (raw === undefined) return false
  try {
    return raw.byteLength === SUITE02_KEY_BYTES && raw[0] === SUITE02
  } finally {
    raw.fill(0)
  }
}

function safeDecodePathSegment(rawSegment: string): string {
  try {
    return decodeURIComponent(rawSegment)
  } catch {
    return ''
  }
}

export function splitShareIdPathname(pathname: string): Readonly<{
  readonly hasTrailingSlash: boolean
  readonly trimmedPathname: string
  readonly lastSegment: string
}> {
  const hasTrailingSlash = pathname.endsWith('/')
  let trimmedPathname = pathname
  while (trimmedPathname.endsWith('/')) trimmedPathname = trimmedPathname.slice(0, -1)
  const lastSegment = safeDecodePathSegment(
    trimmedPathname.slice(trimmedPathname.lastIndexOf('/') + 1),
  )
  return Object.freeze({ hasTrailingSlash, trimmedPathname, lastSegment })
}

/**
 * True when `pathname` carries an explicit Suite-02 share ID segment (e.g. a split-key
 * bare link) without treating trailing-slash subpath directories as share IDs.
 */
export function hasExplicitSuite02ShareIdPath(pathname: string): boolean {
  const { hasTrailingSlash, lastSegment } = splitShareIdPathname(pathname)
  return !hasTrailingSlash && isValidSuite02ShareIdSegment(lastSegment)
}

/**
 * True when `pathname` terminates in a syntactically valid Suite-02 share ID segment,
 * allowing a trailing slash that canonical derivation already verified against the key.
 */
export function hasSuite02ShareIdPathSegment(pathname: string): boolean {
  const { lastSegment } = splitShareIdPathname(pathname)
  return isValidSuite02ShareIdSegment(lastSegment)
}
