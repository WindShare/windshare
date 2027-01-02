import { concatBytes, copyBytes, decodeBase64Url, encodeBase64Url, equalBytes } from './bytes'
import { CryptoError } from './errors'
import { sha256 } from './digest'
import {
  isValidSuite02ShareIdSegment,
  splitShareIdPathname,
  SUITE02,
  SUITE02_KEY_BYTES,
  SUITE02_KEY_CHARACTERS,
  SUITE02_PK_HASH_BYTES,
  SUITE02_READ_SECRET_BYTES,
  SUITE02_SHARE_ID_BYTES,
  SUITE02_SHARE_ID_CHARACTERS,
} from './suite02-format'
import { type CryptoRuntime, defaultCryptoRuntime } from './webcrypto'
import { validNodeAlias } from '../network/contracts/alias'

export {
  SUITE02,
  SUITE02_KEY_BYTES,
  SUITE02_KEY_CHARACTERS,
  SUITE02_SHARE_ID_BYTES,
  SUITE02_SHARE_ID_CHARACTERS,
}

const TEXT_ENCODER = new TextEncoder()
const ORIGIN_RELAY_HINT = '-'
export const MAX_RELAY_HINTS = 8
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
  /** Ordered relay bases with origin shorthand expanded. */
  readonly relays: readonly string[]
  readonly nodeAliases: readonly string[]
}

/** A JOIN may erase its own key even when the caller retains authority to retry. */
export function cloneSuite02Capability(link: Suite02CapabilityLink): Suite02CapabilityLink {
  return Object.freeze({
    suite: link.suite,
    readSecret: copyBytes(link.readSecret),
    pkHash: copyBytes(link.pkHash),
    shareIdRaw: copyBytes(link.shareIdRaw),
    shareId: link.shareId,
    relays: Object.freeze([...link.relays]),
    nodeAliases: Object.freeze([...link.nodeAliases]),
  })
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
    if (encoded.length !== SUITE02_KEY_CHARACTERS || raw === undefined) {
      throw new CryptoError(
        'malformed-key',
        'Suite-02 capability key must be 44 canonical unpadded base64url characters',
      )
    }
    return await decodeSuite02KeyBytes(raw, runtime)
  } finally {
    raw?.fill(0)
  }
}

export async function decodeSuite02KeyBytes(
  raw: Uint8Array,
  runtime: CryptoRuntime,
): Promise<Suite02CapabilityKey> {
  if (raw.byteLength !== SUITE02_KEY_BYTES || raw[0] !== SUITE02) {
    throw new CryptoError('malformed-key', 'Invalid Suite-02 capability key')
  }
  // The owner may clear a decrypted delivery buffer as soon as decoding starts.
  const readSecret = copyBytes(raw.subarray(1, 1 + SUITE02_READ_SECRET_BYTES))
  const pkHash = copyBytes(raw.subarray(1 + SUITE02_READ_SECRET_BYTES))
  try {
    const share = await shareIdentity(pkHash, runtime)
    return Object.freeze({
      suite: SUITE02,
      readSecret,
      pkHash,
      shareIdRaw: share.raw,
      shareId: share.text,
    })
  } catch (error) {
    readSecret.fill(0)
    throw error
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

export function validateRelayHints(hints: readonly string[], nodeAliases: readonly string[]): void {
  if (
    hints.length + nodeAliases.length > MAX_RELAY_HINTS || hints.includes('') ||
    nodeAliases.some(alias => !validNodeAlias(alias)) || new Set(nodeAliases).size !== nodeAliases.length
  ) {
    throw new CryptoError('malformed-link', 'Invalid relay hints')
  }
}

// Resolve against the capability's URL before UI code can substitute its own
// page origin. A separately entered key uses the page that supplies its route.
export function parseRelayHints(url: URL): Pick<Suite02CapabilityLink, 'relays' | 'nodeAliases'> {
  const hints = url.searchParams.getAll('r')
  const nodeAliases = url.searchParams.getAll('n')
  validateRelayHints(hints, nodeAliases)
  if (hints.length + nodeAliases.length === 0) hints.push(ORIGIN_RELAY_HINT)
  const relays = hints.map(hint => {
    if (hint === ORIGIN_RELAY_HINT) return url.origin
    return hint.includes('://') ? hint : `https://${hint}`
  })
  return { relays: Object.freeze(relays), nodeAliases: Object.freeze(nodeAliases) }
}

function resolveBareKeyPathname(pathname: string, shareId: string): string {
  const { hasTrailingSlash, trimmedPathname, lastSegment } = splitShareIdPathname(pathname)
  // Keep an already-present matching shareId (split-key bare link) and do not
  // silently replace a different explicit bare-link shareId with another share.
  if (lastSegment === shareId || (!hasTrailingSlash && isValidSuite02ShareIdSegment(lastSegment))) {
    return pathname
  }
  return `${trimmedPathname}/${shareId}`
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
  try {
    return validateLinkRoute(url, capability)
  } catch (error) {
    capability.readSecret.fill(0)
    throw error
  }
}

function validateLinkRoute(url: URL, capability: Suite02CapabilityKey): Suite02CapabilityLink {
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
    ...parseRelayHints(url),
  })
}
