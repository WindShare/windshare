import { createEd25519Verifier, type Ed25519Verifier, type Ed25519VerifierOptions } from '../crypto/ed25519'
import {
  DESCRIPTOR_OBJECT_BYTES,
  openDescriptorObjectBootstrap,
} from '../crypto/sender-object'
import { encodeBase64Url, equalBytes } from '../crypto/bytes'
import { sha256 } from '../crypto/digest'
import {
  deriveSuite02DescriptorKey,
} from '../crypto/suite02-key-derivation'
import type { Suite02CapabilityKey } from '../crypto/suite02-link'
import {
  decodeCanonicalCbor,
  decodeCanonicalCborWithSchema,
  requireArray,
  requireBoolean,
  requireBytes,
  requireNumericMap,
  requireSigned,
  requireText,
  requireUnsigned,
  CborError,
} from '../protocol/cbor'
import {
  DIRECTORY_FAILURE_CODE_CANCELLED,
  DIRECTORY_FAILURE_CODE_COLLISION,
  DIRECTORY_FAILURE_CODE_PERMANENT,
  DIRECTORY_FAILURE_CODE_PERMISSION,
  DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT,
  DIRECTORY_FAILURE_CODE_RETRYABLE,
  DIRECTORY_FAILURE_CODE_STALE,
  DIRECTORY_FAILURE_CODE_TOO_WIDE,
} from '../protocol/operation-codes'
import { isCatalogName, PATH_POLICY } from './path-policy'

export { PATH_POLICY } from './path-policy'
export {
  DIRECTORY_FAILURE_CODE_CANCELLED,
  DIRECTORY_FAILURE_CODE_COLLISION,
  DIRECTORY_FAILURE_CODE_PERMANENT,
  DIRECTORY_FAILURE_CODE_PERMISSION,
  DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT,
  DIRECTORY_FAILURE_CODE_RETRYABLE,
  DIRECTORY_FAILURE_CODE_STALE,
  DIRECTORY_FAILURE_CODE_TOO_WIDE,
}

export const CATALOG_IDENTITY_BYTES = 16
export const CATALOG_COMMITMENT_BYTES = 32
export const CATALOG_PAGE_ENTRIES = 256
export const CATALOG_DIRECTORY_ENTRIES = 1_048_576
export const MAX_CATALOG_PAYLOAD_BYTES = 60 << 10
export const DIRECTORY_ERROR_OBJECT_BYTES = 16 << 10
export const MINIMUM_CHUNK_BYTES = 1 << 10
export const MAXIMUM_CHUNK_BYTES = 4 << 20

const MAXIMUM_SAFE_INTEGER = BigInt(Number.MAX_SAFE_INTEGER)
const CATALOG_PAGE_SCHEMA = 1n
const DIRECTORY_FAILURE_SCHEMA = 2n
const ACTIVE_CAPABILITIES = 0b111n

export interface ShareDescriptor {
  readonly wireVersion: 2
  readonly suite: 2
  readonly shareInstance: Uint8Array<ArrayBuffer>
  readonly shareInstanceId: string
  readonly syntheticRoot: Uint8Array<ArrayBuffer>
  readonly syntheticRootId: string
  readonly chunkSize: number
  readonly capabilities: bigint
  readonly sender: Ed25519Verifier
  readonly createdAtSeconds: bigint
  readonly pathPolicy: typeof PATH_POLICY
}

export interface CatalogModifiedTime {
  readonly seconds: bigint
  readonly nanoseconds: number
  readonly precision: 1 | 2 | 3
  readonly milliseconds: bigint
}

export type CatalogEntry =
  | {
      readonly kind: 'directory'
      readonly id: Uint8Array<ArrayBuffer>
      readonly idText: string
      readonly name: string
      readonly modifiedTime?: CatalogModifiedTime
    }
  | {
      readonly kind: 'file'
      readonly id: Uint8Array<ArrayBuffer>
      readonly idText: string
      readonly name: string
      readonly expectedSize: bigint
      readonly modifiedTime?: CatalogModifiedTime
    }

type DecodedCatalogPage = Omit<CatalogPage, 'objectCommitment' | 'encodedBytes'>

export interface CatalogPage {
  readonly shareInstance: Uint8Array<ArrayBuffer>
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly generation: Uint8Array<ArrayBuffer>
  readonly generationText: string
  readonly pageIndex: number
  readonly pageCount: number
  readonly terminal: boolean
  readonly previousCommitment: Uint8Array<ArrayBuffer>
  readonly entries: readonly CatalogEntry[]
  readonly omittedCount: bigint
  readonly objectCommitment: Uint8Array<ArrayBuffer>
  /** Exact canonical payload bytes charged to the catalog memory budget. */
  readonly encodedBytes: number
}

export type DirectoryFailureKind =
  | 'stale'
  | 'permission'
  | 'collision'
  | 'too-wide'
  | 'resource-limit'
  | 'permanent'
  | 'retryable'
  | 'cancelled'

export interface DirectoryFailure {
  readonly shareInstance: Uint8Array<ArrayBuffer>
  readonly directoryId: Uint8Array<ArrayBuffer>
  readonly directoryIdText: string
  readonly attemptId: Uint8Array<ArrayBuffer>
  readonly attemptIdText: string
  readonly code: number
  readonly kind: DirectoryFailureKind
  readonly retryable: boolean
  readonly retryAfterMilliseconds?: number
}

export interface CatalogPageRequest {
  readonly directoryId: Uint8Array
  readonly generation?: Uint8Array
  readonly pageIndex: number
}

export type CatalogObject =
  | { readonly kind: 'page'; readonly page: CatalogPage }
  | { readonly kind: 'failure'; readonly failure: DirectoryFailure }

export async function openShareDescriptor(
  object: Uint8Array,
  capability: Suite02CapabilityKey,
  verification: Ed25519VerifierOptions = {},
): Promise<ShareDescriptor> {
  if (object.byteLength === 0 || object.byteLength > DESCRIPTOR_OBJECT_BYTES) {
    throw new CborError('Share descriptor object exceeds its limit')
  }
  const route = { pkHash: capability.pkHash.slice(), shareIdRaw: capability.shareIdRaw.slice() }
  const key = await deriveSuite02DescriptorKey(capability.readSecret, route.pkHash)
  try {
    let decoded: ShareDescriptor | undefined
    const plaintext = await openDescriptorObjectBootstrap(
      route,
      key,
      object,
      (candidate) => {
        decoded = decodeShareDescriptor(candidate, verification)
        return decoded.sender
      },
    )
    decoded ??= decodeShareDescriptor(plaintext, verification)
    return decoded
  } finally {
    key.fill(0)
  }
}

export function decodeShareDescriptor(plaintext: Uint8Array, verification: Ed25519VerifierOptions = {}): ShareDescriptor {
  const fields = requireNumericMap(
    decodeCanonicalCbor(plaintext, DESCRIPTOR_OBJECT_BYTES, 'share descriptor'),
    [0, 1, 2, 3, 4, 5, 6, 7, 8, 9],
    'share descriptor',
  )
  if (requireUnsigned(fields.get(0), 'descriptor schema') !== 1n) {
    throw new CborError('Share descriptor schema is unsupported')
  }
  const wire = requireUnsigned(fields.get(1), 'descriptor wire version')
  const suite = requireUnsigned(fields.get(2), 'descriptor suite')
  if (wire !== 2n || suite !== 2n) {
    throw new CborError('Share descriptor does not use suite-02 wire semantics')
  }
  const shareInstance = requireBytes(
    fields.get(3),
    CATALOG_IDENTITY_BYTES,
    'share instance',
    true,
  )
  const syntheticRoot = requireBytes(
    fields.get(4),
    CATALOG_IDENTITY_BYTES,
    'synthetic root',
    true,
  )
  const chunkSizeValue = requireUnsigned(fields.get(5), 'descriptor chunk size')
  if (
    chunkSizeValue < BigInt(MINIMUM_CHUNK_BYTES) ||
    chunkSizeValue > BigInt(MAXIMUM_CHUNK_BYTES) ||
    (chunkSizeValue & (chunkSizeValue - 1n)) !== 0n
  ) {
    throw new CborError('Share descriptor chunk size is outside the power-of-two range')
  }
  const capabilities = requireUnsigned(fields.get(6), 'descriptor capabilities')
  if ((capabilities & ~ACTIVE_CAPABILITIES) !== 0n) {
    throw new CborError('Share descriptor enables an unknown capability')
  }
  const senderPublicKey = requireBytes(fields.get(7), 32, 'sender public key', true)
  const createdAtSeconds = requireUnsigned(fields.get(8), 'descriptor creation time')
  const pathPolicy = requireText(fields.get(9), 'descriptor path policy')
  if (createdAtSeconds > MAXIMUM_SAFE_INTEGER || pathPolicy !== PATH_POLICY) {
    throw new CborError('Share descriptor uses an unsupported time or path policy')
  }
  return Object.freeze({
    wireVersion: 2,
    suite: 2,
    shareInstance,
    shareInstanceId: encodeBase64Url(shareInstance),
    syntheticRoot,
    syntheticRootId: encodeBase64Url(syntheticRoot),
    chunkSize: Number(chunkSizeValue),
    capabilities,
    sender: createEd25519Verifier(senderPublicKey, verification),
    createdAtSeconds,
    pathPolicy: PATH_POLICY,
  })
}

export async function decodeCatalogPayload(
  payload: Uint8Array, descriptor: ShareDescriptor, request: CatalogPageRequest,
): Promise<CatalogObject> {
  requirePageRequest(request)
  const decoded = decodeCanonicalCborWithSchema(
    payload, MAX_CATALOG_PAYLOAD_BYTES, 'catalog payload', value => {
      if (!(value instanceof Map)) throw new CborError('Catalog payload is not a record')
      const schema = requireUnsigned(value.get(0), 'catalog payload schema')
      switch (schema) {
        case CATALOG_PAGE_SCHEMA:
          return { kind: 'page', page: decodeCatalogPageFields(value) } as const
        case DIRECTORY_FAILURE_SCHEMA:
          if (request.pageIndex !== 0 || request.generation !== undefined ||
              payload.byteLength > DIRECTORY_ERROR_OBJECT_BYTES) throw new CborError('Unexpected directory failure')
          return { kind: 'failure', failure: decodeDirectoryFailureFields(value) } as const
        default:
          throw new CborError('Catalog payload schema is unsupported')
      }
    },
  )
  if (decoded.kind === 'page') {
    const page = await commitCatalogPage(decoded.page, payload)
    requireCatalogPageIdentity(page, descriptor, request)
    return Object.freeze({ kind: 'page', page })
  }
  const { failure } = decoded
  if (!equalBytes(failure.shareInstance, descriptor.shareInstance) ||
      !equalBytes(failure.directoryId, request.directoryId)) {
    throw new CborError('Directory failure does not answer its authenticated request')
  }
  return Object.freeze({ kind: 'failure', failure })
}

export async function decodeCatalogPage(payload: Uint8Array): Promise<CatalogPage> {
  return commitCatalogPage(decodeCanonicalCborWithSchema(
    payload, MAX_CATALOG_PAYLOAD_BYTES, 'catalog page', decodeCatalogPageFields,
  ), payload)
}

async function commitCatalogPage(page: DecodedCatalogPage, payload: Uint8Array): Promise<CatalogPage> {
  return Object.freeze({ ...page, objectCommitment: await sha256(payload), encodedBytes: payload.byteLength })
}

// Only entry names use the frozen path policy. Every other field is non-text;
// descriptor policy strings and session/control text keep generic CBOR NFC.
function decodeCatalogPageFields(value: unknown): DecodedCatalogPage {
  const fields = requireNumericMap(
    value,
    [0, 1, 2, 3, 4, 5, 6, 7, 8],
    'catalog page',
  )
  if (requireUnsigned(fields.get(0), 'catalog schema') !== CATALOG_PAGE_SCHEMA) {
    throw new CborError('Catalog page schema is unsupported')
  }
  const shareInstance = requireBytes(fields.get(1), 16, 'catalog share instance', true)
  const directoryId = requireBytes(fields.get(2), 16, 'catalog directory ID', true)
  const generation = requireBytes(fields.get(3), 16, 'catalog generation', true)
  const pageIndexValue = requireUnsigned(fields.get(4), 'catalog page index')
  if (pageIndexValue > 0xffff_ffffn) throw new CborError('Catalog page index is too large')
  const pageCountValue = requireUnsigned(fields.get(5), 'catalog page count')
  if (
    pageCountValue === 0n ||
    pageCountValue > BigInt(CATALOG_DIRECTORY_ENTRIES) ||
    pageIndexValue >= pageCountValue
  ) {
    throw new CborError('Catalog page count is inconsistent')
  }
  const pageIndex = Number(pageIndexValue)
  const pageCount = Number(pageCountValue)
  const terminal = pageIndex + 1 === pageCount
  const previousCommitment = requireBytes(fields.get(6), 32, 'catalog previous commitment')
  const zeroPrevious = previousCommitment.every((byte) => byte === 0)
  if ((pageIndex === 0 && !zeroPrevious) || (pageIndex > 0 && zeroPrevious)) {
    throw new CborError('Catalog previous commitment is inconsistent with page index')
  }
  const rawEntries = requireArray(fields.get(7), CATALOG_PAGE_ENTRIES, 'catalog entries')
  if (rawEntries.length === 0 && (pageIndex !== 0 || pageCount !== 1)) {
    throw new CborError('Catalog page must contain at least one entry in a multi-page directory')
  }
  const entries = rawEntries.map(decodeCatalogEntry)
  const omittedCount = requireUnsigned(fields.get(8), 'catalog omitted count')
  if (omittedCount > BigInt(CATALOG_DIRECTORY_ENTRIES - entries.length)) {
    throw new CborError('Catalog omitted count is inconsistent')
  }
  return {
    shareInstance,
    directoryId,
    directoryIdText: encodeBase64Url(directoryId),
    generation,
    generationText: encodeBase64Url(generation),
    pageIndex,
    pageCount,
    terminal,
    previousCommitment,
    entries: Object.freeze(entries),
    omittedCount,
  }
}

export function decodeDirectoryFailure(payload: Uint8Array): DirectoryFailure {
  return decodeDirectoryFailureFields(decodeCanonicalCbor(payload, DIRECTORY_ERROR_OBJECT_BYTES, 'directory failure'))
}

function decodeDirectoryFailureFields(value: unknown): DirectoryFailure {
  const fields = requireNumericMap(
    value,
    [0, 1, 2, 3, 4, 5, 6],
    'directory failure',
  )
  if (requireUnsigned(fields.get(0), 'directory failure schema') !== DIRECTORY_FAILURE_SCHEMA) {
    throw new CborError('Directory failure schema is unsupported')
  }
  const shareInstance = requireBytes(fields.get(1), 16, 'failure share instance', true)
  const directoryId = requireBytes(fields.get(2), 16, 'failure directory ID', true)
  const attemptId = requireBytes(fields.get(3), 16, 'failure attempt ID', true)
  const codeValue = requireUnsigned(fields.get(4), 'directory failure code')
  const retryable = requireBoolean(fields.get(5), 'directory retryable')
  if (codeValue < BigInt(DIRECTORY_FAILURE_CODE_STALE) || codeValue > BigInt(DIRECTORY_FAILURE_CODE_CANCELLED)) {
    throw new CborError('Directory failure code is outside its scope')
  }
  const retryAfter = fields.get(6)
  let retryAfterMilliseconds: number | undefined
  if (retryable) {
    const delay = requireUnsigned(retryAfter, 'directory retry delay')
    if (delay < 250n || delay > 30_000n) {
      throw new CborError('Directory retry delay is outside its frozen range')
    }
    retryAfterMilliseconds = Number(delay)
  } else if (retryAfter !== null) {
    throw new CborError('Permanent directory failure carries a retry delay')
  }
  const code = Number(codeValue)
  if (code === DIRECTORY_FAILURE_CODE_RETRYABLE && !retryable) {
    throw new CborError('Directory transient I/O must be retryable')
  }
  return Object.freeze({
    shareInstance,
    directoryId,
    directoryIdText: encodeBase64Url(directoryId),
    attemptId,
    attemptIdText: encodeBase64Url(attemptId),
    code,
    kind: directoryFailureKind(code),
    retryable,
    ...(retryAfterMilliseconds === undefined ? {} : { retryAfterMilliseconds }),
  })
}

function decodeCatalogEntry(value: unknown): CatalogEntry {
  const fields = requireArray(value, 7, 'catalog entry')
  if (fields.length !== 7) throw new CborError('Catalog entry has the wrong field count')
  const kind = requireUnsigned(fields[0], 'catalog entry kind')
  const id = requireBytes(fields[1], 16, 'catalog entry ID', true)
  const name = requireCatalogName(fields[2])
  const modifiedTime = decodeModifiedTime(fields[4], fields[5], fields[6])
  if (kind === 1n) {
    if (fields[3] !== null) throw new CborError('Directory entry carries a file size')
    return Object.freeze({
      kind: 'directory',
      id,
      idText: encodeBase64Url(id),
      name,
      ...(modifiedTime === undefined ? {} : { modifiedTime }),
    })
  }
  if (kind !== 2n) throw new CborError('Catalog entry kind is unsupported')
  const expectedSize = requireUnsigned(fields[3], 'catalog expected size')
  if (expectedSize > MAXIMUM_SAFE_INTEGER) {
    throw new CborError('Catalog file size exceeds the browser-safe wire range')
  }
  return Object.freeze({
    kind: 'file',
    id,
    idText: encodeBase64Url(id),
    name,
    expectedSize,
    ...(modifiedTime === undefined ? {} : { modifiedTime }),
  })
}

function decodeModifiedTime(
  secondsValue: unknown,
  nanosecondsValue: unknown,
  precisionValue: unknown,
): CatalogModifiedTime | undefined {
  const nanoseconds = requireUnsigned(nanosecondsValue, 'modified nanoseconds')
  const precision = requireUnsigned(precisionValue, 'modified precision')
  if (secondsValue === null) {
    if (nanoseconds !== 0n || precision !== 0n) {
      throw new CborError('Absent modified time carries data')
    }
    return undefined
  }
  const seconds = requireSigned(secondsValue, 'modified seconds')
  if (
    seconds < -MAXIMUM_SAFE_INTEGER ||
    seconds > MAXIMUM_SAFE_INTEGER ||
    nanoseconds >= 1_000_000_000n ||
    precision < 1n ||
    precision > 3n ||
    (precision === 1n && nanoseconds !== 0n) ||
    (precision === 2n && nanoseconds % 1_000_000n !== 0n)
  ) {
    throw new CborError('Modified time is outside its portable precision')
  }
  return Object.freeze({
    seconds,
    nanoseconds: Number(nanoseconds),
    precision: Number(precision) as 1 | 2 | 3,
    milliseconds: seconds * 1_000n + nanoseconds / 1_000_000n,
  })
}

function requireCatalogName(name: unknown): string {
  if (typeof name !== 'string' || !isCatalogName(name)) {
    throw new CborError('Catalog entry name is not a safe path segment')
  }
  return name
}

function requirePageRequest(request: CatalogPageRequest): void {
  requireBytes(request.directoryId, 16, 'requested directory ID', true)
  if (!Number.isInteger(request.pageIndex) || request.pageIndex < 0 || request.pageIndex > 0xffff_ffff) {
    throw new CborError('Requested catalog page index is invalid')
  }
  if (request.pageIndex > 0 && request.generation === undefined) {
    throw new CborError('Later catalog pages require a generation identity')
  }
  if (request.generation !== undefined) {
    requireBytes(request.generation, 16, 'requested catalog generation', true)
  }
}

function requireCatalogPageIdentity(
  page: CatalogPage,
  descriptor: ShareDescriptor,
  request: CatalogPageRequest,
): void {
  if (
    !equalBytes(page.shareInstance, descriptor.shareInstance) ||
    !equalBytes(page.directoryId, request.directoryId) ||
    page.pageIndex !== request.pageIndex ||
    (request.generation !== undefined && !equalBytes(page.generation, request.generation))
  ) {
    throw new CborError('Catalog page does not answer its authenticated request')
  }
}

function directoryFailureKind(code: number): DirectoryFailureKind {
  switch (code) {
    case DIRECTORY_FAILURE_CODE_STALE: return 'stale'
    case DIRECTORY_FAILURE_CODE_PERMISSION: return 'permission'
    case DIRECTORY_FAILURE_CODE_COLLISION: return 'collision'
    case DIRECTORY_FAILURE_CODE_TOO_WIDE: return 'too-wide'
    case DIRECTORY_FAILURE_CODE_RESOURCE_LIMIT: return 'resource-limit'
    case DIRECTORY_FAILURE_CODE_PERMANENT: return 'permanent'
    case DIRECTORY_FAILURE_CODE_RETRYABLE: return 'retryable'
    case DIRECTORY_FAILURE_CODE_CANCELLED: return 'cancelled'
    default: throw new CborError('Directory failure code is unknown')
  }
}
