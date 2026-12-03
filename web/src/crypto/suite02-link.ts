import { concatBytes, decodeBase64Url, encodeBase64Url, equalBytes } from './bytes'
import { CryptoError } from './errors'
import { sha256 } from './digest'
import {
  SUITE02_PK_HASH_BYTES,
  SUITE02_READ_SECRET_BYTES,
} from './suite02-key-derivation'
import { type CryptoRuntime, defaultCryptoRuntime } from './webcrypto'
import { validNodeAlias } from '../network/contracts/alias'

export const SUITE02 = 0x02
export const SUITE02_SHARE_ID_BYTES = 12
export const SUITE02_SHARE_ID_CHARACTERS = 16
export const SUITE02_KEY_BYTES = 1 + SUITE02_READ_SECRET_BYTES + SUITE02_PK_HASH_BYTES
export const SUITE02_KEY_CHARACTERS = 44

const TEXT_ENCODER = new TextEncoder()
const SENDER_KEY_DOMAIN = TEXT_ENCODER.encode('windshare/v2 sender-key\0')
const SHARE_ID_DOMAIN = TEXT_ENCODER.encode('windshare/v2 share-id\0')

export interface Suite02CapabilityKey {
  readonly suite: typeof SUITE02
  readonly readSecret: Uint8Array<ArrayBuffer>
  readonly pkHash: Uint8Array<ArrayBuffer>
  readonly shareIdRaw: Uint8Array<ArrayBuffer>
  readonly shareId: string
}

export interface Suite02CapabilityLink extends Suite02CapabilityKey {
  /** Ordered relay bases, including the link origin when no hints are present. */
  readonly relays: readonly string[]
  readonly nodeAliases: readonly string[]
}

export async function suite02ShareIdRaw(
  pkHash: Uint8Array,
  runtime: CryptoRuntime,
): Promise<Uint8Array<ArrayBuffer>> {
  if (pkHash.byteLength !== SUITE02_PK_HASH_BYTES) {
    throw new CryptoError('malformed-key', 'Suite-02 pkHash must be exactly 16 bytes')
  }
  const digest = await sha256(concatBytes([SHARE_ID_DOMAIN, pkHash]), runtime)
  return digest.slice(0, SUITE02_SHARE_ID_BYTES)
}

async function shareIdentity(
  pkHash: Uint8Array,
  runtime: CryptoRuntime,
): Promise<{ readonly raw: Uint8Array<ArrayBuffer>; readonly text: string }> {
  const raw = await suite02ShareIdRaw(pkHash, runtime)
  return { raw, text: encodeBase64Url(raw) }
}

export async function suite02SenderKeyHash(
  senderPublicKey: Uint8Array,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<Uint8Array<ArrayBuffer>> {
  if (senderPublicKey.byteLength !== 32) {
    throw new CryptoError('invalid-key-material', 'Ed25519 sender public key must be 32 bytes')
  }
  const digest = await sha256(concatBytes([SENDER_KEY_DOMAIN, senderPublicKey]), runtime)
  return digest.slice(0, SUITE02_PK_HASH_BYTES)
}

// URL fragments and normalized key input must name one canonical payload;
// searching for another '#' could silently combine two different capabilities.
export async function decodeSuite02CapabilityKey(
  encoded: string,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<Suite02CapabilityKey> {
  const raw = decodeBase64Url(encoded)
  try {
    if (
      encoded.length !== SUITE02_KEY_CHARACTERS ||
      raw?.byteLength !== SUITE02_KEY_BYTES ||
      raw[0] !== SUITE02
    ) {
      throw new CryptoError(
        'malformed-key',
        'Suite-02 capability key must be 44 canonical unpadded base64url characters',
      )
    }
    const readSecret = raw.slice(1, 1 + SUITE02_READ_SECRET_BYTES)
    const pkHash = raw.slice(1 + SUITE02_READ_SECRET_BYTES)
    const share = await shareIdentity(pkHash, runtime)
    return Object.freeze({
      suite: SUITE02,
      readSecret,
      pkHash,
      shareIdRaw: share.raw,
      shareId: share.text,
    })
  } finally {
    raw?.fill(0)
  }
}

export async function encodeSuite02CapabilityKey(
  readSecret: Uint8Array,
  pkHash: Uint8Array,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<Suite02CapabilityKey & { readonly encoded: string }> {
  if (
    readSecret.byteLength !== SUITE02_READ_SECRET_BYTES ||
    pkHash.byteLength !== SUITE02_PK_HASH_BYTES
  ) {
    throw new CryptoError('invalid-key-material', 'Suite-02 capability key material has invalid width')
  }
  const raw = concatBytes([Uint8Array.of(SUITE02), readSecret, pkHash])
  const share = await shareIdentity(pkHash, runtime)
  return Object.freeze({
    suite: SUITE02,
    readSecret: readSecret.slice(),
    pkHash: pkHash.slice(),
    shareIdRaw: share.raw,
    shareId: share.text,
    encoded: encodeBase64Url(raw),
  })
}

// Resolve against the capability's URL before UI code can substitute its own
// page origin. A separately entered key uses the page that supplies its route.
export function capabilityRelays(url: URL): readonly string[] {
  const hints = url.searchParams.getAll('r')
  capabilityNodeAliases(url)
  if (hints.length > 0) return Object.freeze(hints.map(hint => hint.includes('://') ? hint : `https://${hint}`))
  return Object.freeze(url.searchParams.has('n') ? [] : [url.origin])
}

export function capabilityNodeAliases(url: URL): readonly string[] {
  const aliases = url.searchParams.getAll('n'), relays = url.searchParams.getAll('r')
  if (aliases.length + relays.length > 8 || aliases.some(alias => !validNodeAlias(alias)) || new Set(aliases).size !== aliases.length || relays.includes('')) {
    throw new CryptoError('malformed-link', 'Invalid relay hints')
  }
  return Object.freeze(aliases)
}

function isValidSuite02ShareIdSegment(segment: string): boolean {
  return (
    segment.length === SUITE02_SHARE_ID_CHARACTERS &&
    decodeBase64Url(segment)?.byteLength === SUITE02_SHARE_ID_BYTES
  )
}

function safeDecodePathSegment(rawSegment: string): string {
  try {
    return decodeURIComponent(rawSegment)
  } catch {
    return ''
  }
}

function resolveBareKeyPathname(pathname: string, shareId: string): string {
  const hasTrailingSlash = pathname.endsWith('/')
  let trimmed = pathname
  while (trimmed.endsWith('/')) trimmed = trimmed.slice(0, -1)
  const segment = safeDecodePathSegment(trimmed.slice(trimmed.lastIndexOf('/') + 1))
  // Keep an already-present matching shareId (split-key bare link) and do not
  // silently replace a different explicit bare-link shareId with another share.
  if (segment === shareId || (!hasTrailingSlash && isValidSuite02ShareIdSegment(segment))) {
    return pathname
  }
  return `${trimmed}/${shareId}`
}

/**
 * Expand a bare Suite-02 capability key against `pageUrl` into a canonical share URL
 * without exposing `readSecret`. Preserves subpath prefixes, `?r=`/`?n=` hints, and
 * any explicit bare-link `/<shareId>` segment already present on `pageUrl`.
 */
export async function buildSuite02BareKeyUrl(
  bareKeyInput: string,
  pageUrl: string,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<string> {
  const trimmed = bareKeyInput.trim()
  // A copied leading '#' is an input convenience, not part of the key format.
  const normalizedKey = trimmed.startsWith('#') ? trimmed.slice(1).trim() : trimmed
  const capability = await decodeSuite02CapabilityKey(normalizedKey, runtime)
  let shareId: string
  try {
    shareId = capability.shareId
  } finally {
    capability.readSecret.fill(0)
  }
  const resolved = new URL(pageUrl)
  resolved.pathname = resolveBareKeyPathname(resolved.pathname, shareId)
  resolved.hash = normalizedKey
  return resolved.href
}

export async function parseSuite02CapabilityLink(
  input: string,
  runtime: CryptoRuntime = defaultCryptoRuntime(),
): Promise<Suite02CapabilityLink> {
  const trimmed = input.trim()
  if (trimmed.includes('\\')) {
    throw new CryptoError('malformed-link', 'Suite-02 capability URL contains a backslash')
  }
  let url: URL
  try {
    url = new URL(trimmed)
  } catch {
    // Omit the native TypeError cause: browsers such as Firefox echo the raw
    // input URL (including its #fragment readSecret) in the error message.
    throw new CryptoError('malformed-link', 'Suite-02 capability URL is invalid')
  }
  if (url.protocol === '' || url.host === '' || url.hash.length <= 1) {
    throw new CryptoError('malformed-link', 'Suite-02 capability URL is incomplete')
  }
  const capability = await decodeSuite02CapabilityKey(url.hash.slice(1), runtime)
  let path = url.pathname
  while (path.endsWith('/')) path = path.slice(0, -1)
  const lastSlash = path.lastIndexOf('/')
  let shareId: string
  try {
    shareId = decodeURIComponent(path.slice(lastSlash + 1))
  } catch (cause) {
    throw new CryptoError('malformed-share-id', 'Suite-02 share ID is not valid UTF-8', {
      cause,
    })
  }
  const decodedShareId = decodeBase64Url(shareId)
  if (
    shareId.length !== SUITE02_SHARE_ID_CHARACTERS ||
    decodedShareId?.byteLength !== SUITE02_SHARE_ID_BYTES ||
    !equalBytes(decodedShareId, capability.shareIdRaw)
  ) {
    throw new CryptoError(
      'malformed-share-id',
      'Suite-02 URL route is not the deterministic image of its fragment pkHash',
    )
  }
  return Object.freeze({
    ...capability,
    relays: capabilityRelays(url),
    nodeAliases: capabilityNodeAliases(url),
  })
}
