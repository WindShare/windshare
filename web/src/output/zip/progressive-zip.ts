import { bigintToSafeNumber, type ByteRange } from '../../content/geometry'
import { FaultScope, SourceFaultCode, TransferFaultError, sourceFault } from '../../transfer/fault'
import type { OutputTraceSource } from '../diagnostics'
import type { CompletedOutputFile } from '../../transfer/output-port'
import { NATIVE_WRITE_CHUNK_BYTES } from '../native-object/client'
import type { NativeObjectIO } from '../native-object/contracts'
import type { ObjectCheckpointCoordinator } from '../native-object/coordinator'
import type { ReceiveStore } from '../store/database'
import {
  fileRecordId,
  fromRangeTuples,
  hasUnfinishedCheckpoints,
  toRangeTuples,
  type ReceiveFileRecord,
  type ZipEntryLayoutRecord,
} from '../store/types'
import { completeZipEntryCrc, insertZipCrcRange, zipBytesCrc32, type ZipCrcRange } from './crc-ranges'
import { completeZipMember, zipMemberCoordinates } from './member'
import { completedZipMembers, hasZipPayload, planStoredZipMember, recoverZipMembers, type StoredZipMember } from './stored-members'
import {
  checkedZipAdd,
  encodeZipCentralDirectoryRecord,
  encodeZipDataDescriptor,
  encodeZipEndRecords,
  encodeZipLocalHeader,
  normalizeZipEntry,
  planZipEntry,
  requiresZip64End,
  type NormalizedZipEntry,
  type ZipEntryPlanV1,
} from './policy'

const DIR_ENTRY_PREFIX = '__dir__:'
// Match the worker client's chunk ceiling so each finalization batch maps to one worker write.
const FINALIZE_WRITE_BATCH_BYTES = NATIVE_WRITE_CHUNK_BYTES
/** Small partial ZIP exports copy payload bytes into RAM so resume/delete cannot cancel the handoff. */
const PARTIAL_ZIP_DETACH_MAX_BYTES = 16n * 1024n * 1024n

export interface PreparedPartialZip {
  readonly blob: Blob
  readonly backing: 'detached' | 'source-file'
}

interface PartialZipOptions {
  readonly detachMaxBytes?: bigint
  readonly signal?: AbortSignal
}

export interface ProgressiveZipEntryInput {
  readonly fileId: string
  readonly path: readonly string[]
  readonly revision: string
  readonly sourceMetadata?: string
  readonly exactSize: bigint
  readonly modifiedTimeMilliseconds?: bigint
}

export interface OpenedProgressiveZipFile {
  /** Previously persisted record exposed for source-change verification on reopen. */
  readonly record: StoredZipMember
  /** Revision identity authorized for the current write attempt. */
  readonly activeRevision: string
  readonly activeSourceMetadata?: string
  readonly plan: ZipEntryPlanV1
  readonly completedRanges: readonly ByteRange[]
  crcRanges: readonly ZipCrcRange[]
}

interface ReservedZipSlot {
  readonly plan: ZipEntryPlanV1
  readonly coords: ReturnType<typeof zipMemberCoordinates>
  readonly sequence: number
}

/**
 * Resumable single-object OPFS ZIP64 writer.
 * Allocates fixed non-overlapping slots per file inside ONE OPFS SyncAccessHandle so
 * parallel writes never duplicate disk usage, flushing physical bytes before every IDB write.
 */
export class ProgressiveZipWriter {
  readonly #taskId: string
  readonly #store: ReceiveStore
  readonly #io: ObjectCheckpointCoordinator
  readonly #entries = new Map<string, StoredZipMember>()
  readonly #pendingDirectories = new Map<string, Promise<void>>()
  readonly #pendingFiles = new Map<string, Promise<OpenedProgressiveZipFile>>()
  #allocatedLength = 0n
  #nextSequence: number

  private constructor(
    taskId: string,
    store: ReceiveStore,
    io: ObjectCheckpointCoordinator,
    existing: readonly StoredZipMember[],
  ) {
    this.#taskId = taskId
    this.#store = store
    this.#io = io
    let maxSeq = 0
    for (const row of existing) {
      this.#entries.set(row.fileId, row)
      if (row.zipEntry.endOffset > this.#allocatedLength) this.#allocatedLength = row.zipEntry.endOffset
      const seq = row.zipEntry.sequence
      if (seq > maxSeq) maxSeq = seq
    }
    this.#nextSequence = maxSeq + 1
  }

  static async open(
    taskId: string,
    store: ReceiveStore,
    io: ObjectCheckpointCoordinator,
    trace?: OutputTraceSource,
  ): Promise<ProgressiveZipWriter> {
    const existing = await store.listTaskFiles(taskId)
    const physicalSize = await io.size()
    const members = await recoverZipMembers(existing, physicalSize, io, store, trace)
    return new ProgressiveZipWriter(taskId, store, io, members)
  }

  get allocatedLength(): bigint {
    return this.#allocatedLength
  }

  hasUnfinishedCheckpoints(): boolean {
    return hasUnfinishedCheckpoints(this.#entries.values())
  }

  completedFile(fileId: string): CompletedOutputFile | undefined {
    const existing = this.#entries.get(fileId)
    if (existing?.zipEntry.kind !== 'file' || existing.status !== 'completed') {
      return undefined
    }
    return Object.freeze({ size: existing.size })
  }

  async ensureDirectory(directoryId: string, path: readonly string[], modifiedTimeMilliseconds?: bigint): Promise<void> {
    const key = `${DIR_ENTRY_PREFIX}${directoryId}`
    if (this.#entries.has(key)) return
    const pending = this.#pendingDirectories.get(key)
    if (pending !== undefined) return pending

    const operation = this.#allocateDirectory(key, path, modifiedTimeMilliseconds)
    this.#pendingDirectories.set(key, operation)
    try {
      await operation
    } finally {
      if (this.#pendingDirectories.get(key) === operation) {
        this.#pendingDirectories.delete(key)
      }
    }
  }

  async openFile(input: ProgressiveZipEntryInput): Promise<OpenedProgressiveZipFile> {
    const existing = this.#entries.get(input.fileId)
    if (existing !== undefined) {
      return this.#reopenFile(existing, input)
    }
    const pending = this.#pendingFiles.get(input.fileId)
    if (pending !== undefined) return pending

    const operation = this.#allocateFile(input)
    this.#pendingFiles.set(input.fileId, operation)
    try {
      return await operation
    } finally {
      if (this.#pendingFiles.get(input.fileId) === operation) {
        this.#pendingFiles.delete(input.fileId)
      }
    }
  }

  // Advance layout offsets and sequence synchronously before any async I/O so
  // concurrent directory/file allocations never claim overlapping byte slots or
  // rewind `#allocatedLength`.
  #reserveSlot(normalized: NormalizedZipEntry): ReservedZipSlot {
    const plan = planZipEntry(normalized, this.#allocatedLength)
    const coords = zipMemberCoordinates(plan)
    const sequence = this.#nextSequence++
    this.#allocatedLength = coords.endOffset
    return { plan, coords, sequence }
  }

  async #allocateDirectory(
    key: string,
    path: readonly string[],
    modifiedTimeMilliseconds?: bigint,
  ): Promise<void> {
    const normalized = normalizeZipEntry({
      kind: 'directory',
      path,
      ...(modifiedTimeMilliseconds === undefined ? {} : { modifiedTimeMilliseconds }),
    })
    const { plan, coords, sequence } = this.#reserveSlot(normalized)
    const header = encodeZipLocalHeader(plan)
    const done = completeZipMember(plan, 0n, 0)
    // Directory entries carry zero payload bytes, so local header and descriptor are contiguous.
    const recordBytes = new Uint8Array(header.byteLength + done.descriptor.byteLength)
    recordBytes.set(header, 0)
    recordBytes.set(done.descriptor, header.byteLength)

    await this.#io.writeAt(plan.localHeaderOffset, recordBytes)

    const zipEntry: ZipEntryLayoutRecord = Object.freeze({
      sequence,
      kind: 'directory',
      localHeaderOffset: plan.localHeaderOffset,
      payloadOffset: coords.payloadOffset,
      descriptorOffset: coords.descriptorOffset,
      endOffset: coords.endOffset,
      crcRanges: Object.freeze([]),
      crc32: 0,
      ...(modifiedTimeMilliseconds === undefined ? {} : { modifiedTimeMilliseconds }),
    })
    const row: StoredZipMember = Object.freeze({
      id: fileRecordId(this.#taskId, key),
      taskId: this.#taskId,
      fileId: key,
      revision: 'dir',
      path,
      size: 0n,
      completedRanges: Object.freeze([]),
      status: 'completed',
      zipEntry,
    })
    await this.#io.checkpoint('zip-directory', () => this.#store.putFile(row))
    this.#entries.set(key, row)
  }

  #reopenFile(
    existing: StoredZipMember,
    input: ProgressiveZipEntryInput,
  ): OpenedProgressiveZipFile {
    // A slot's neighbours stay at their original offsets even if its entire payload was evicted.
    if (existing.size !== input.exactSize) {
      throw new TransferFaultError(sourceFault(FaultScope.FileLocal, SourceFaultCode.RevisionChanged),
        'Source size changed after the ZIP member was allocated')
    }
    const zip = existing.zipEntry
    const plan = planStoredZipMember(existing, zip.localHeaderOffset)
    return {
      record: existing,
      activeRevision: input.revision,
      ...(input.sourceMetadata === undefined ? {} : { activeSourceMetadata: input.sourceMetadata }),
      plan,
      completedRanges: fromRangeTuples(existing.completedRanges),
      crcRanges: zip.crcRanges,
    }
  }

  async #allocateFile(input: ProgressiveZipEntryInput): Promise<OpenedProgressiveZipFile> {
    const normalized = normalizeZipEntry({
      kind: 'file',
      path: input.path,
      exactSize: input.exactSize,
      ...(input.modifiedTimeMilliseconds === undefined
        ? {}
        : { modifiedTimeMilliseconds: input.modifiedTimeMilliseconds }),
    })
    const { plan, coords, sequence } = this.#reserveSlot(normalized)

    await this.#io.writeAt(plan.localHeaderOffset, encodeZipLocalHeader(plan))
    const zipEntry: ZipEntryLayoutRecord = Object.freeze({
      sequence,
      kind: 'file',
      localHeaderOffset: plan.localHeaderOffset,
      payloadOffset: coords.payloadOffset,
      descriptorOffset: coords.descriptorOffset,
      endOffset: coords.endOffset,
      crcRanges: Object.freeze([]),
      ...(input.modifiedTimeMilliseconds === undefined
        ? {}
        : { modifiedTimeMilliseconds: input.modifiedTimeMilliseconds }),
    })
    const row: StoredZipMember = Object.freeze({
      id: fileRecordId(this.#taskId, input.fileId),
      taskId: this.#taskId,
      fileId: input.fileId,
      revision: input.revision,
      ...(input.sourceMetadata === undefined ? {} : { sourceMetadata: input.sourceMetadata }),
      path: input.path,
      size: input.exactSize,
      completedRanges: Object.freeze([]),
      status: 'receiving',
      zipEntry,
    })
    await this.#io.checkpoint('zip-file-allocate', () => this.#store.putFile(row))
    this.#entries.set(input.fileId, row)
    return {
      record: row,
      activeRevision: input.revision,
      ...(input.sourceMetadata === undefined ? {} : { activeSourceMetadata: input.sourceMetadata }),
      plan,
      completedRanges: Object.freeze([]),
      crcRanges: Object.freeze([]),
    }
  }

  async writeFileSlice(
    opened: OpenedProgressiveZipFile,
    offset: bigint,
    data: Uint8Array,
  ): Promise<void> {
    if (data.byteLength === 0) return
    const end = offset + BigInt(data.byteLength)
    if (offset < 0n || end > opened.plan.exactSize) throw new RangeError('Write exceeds the ZIP member payload')
    const crc32 = zipBytesCrc32(data)
    await this.#io.mutate(async io => {
      const coverage = insertZipCrcRange(opened.crcRanges, { start: offset, end, crc32 })
      if (coverage === opened.crcRanges) return
      await io.writeAt(opened.record.zipEntry.payloadOffset + offset, data)
      opened.crcRanges = coverage
    })
  }

  async checkpointFile(
    opened: OpenedProgressiveZipFile,
    ranges: readonly ByteRange[],
  ): Promise<void> {
    const updated = buildUpdatedZipFileRecord(opened, ranges, 'receiving')
    await this.#io.checkpoint('zip-file-checkpoint', () => this.#store.putFile(updated))
    this.#entries.set(updated.fileId, updated)
  }

  async commitFile(
    opened: OpenedProgressiveZipFile,
    ranges: readonly ByteRange[],
  ): Promise<void> {
    const updated = await this.#finishMember(opened, ranges)
    await this.#io.checkpoint('zip-file-commit', () => this.#store.putFile(updated))
    this.#entries.set(updated.fileId, updated)
  }

  async commitSingleFile(
    opened: OpenedProgressiveZipFile,
    ranges: readonly ByteRange[],
    persist: (member: StoredZipMember, sealedSize: bigint) => Promise<void>,
  ): Promise<void> {
    // The only member and its central directory must survive a tab close together.
    if (this.#entries.size !== 1 || !this.#entries.has(opened.record.fileId)) {
      throw new Error('Single-file ZIP requires exactly one member')
    }
    const member = await this.#finishMember(opened, ranges)
    const sealedSize = await this.#writeTail([member])
    await this.#io.checkpoint('zip-single-file-commit', () => persist(member, sealedSize))
    this.#entries.set(member.fileId, member)
  }

  async #finishMember(
    opened: OpenedProgressiveZipFile,
    ranges: readonly ByteRange[],
  ): Promise<StoredZipMember> {
    const crc32 = completeZipEntryCrc(opened.crcRanges, opened.plan.exactSize)
    if (crc32 === undefined) {
      throw new Error('ZIP file payload CRC ranges are incomplete at commit')
    }
    const descriptor = encodeZipDataDescriptor(opened.plan, crc32)
    await this.#io.writeAt(opened.record.zipEntry.descriptorOffset, descriptor)
    return buildUpdatedZipFileRecord(opened, ranges, 'completed', crc32)
  }

  /** Appends Central Directory + EOCD records to the OPFS file and returns its exact sealed length. */
  async finalize(): Promise<bigint> {
    const size = await this.#writeTail(completedZipMembers(this.#entries.values()))
    await this.#io.flush()
    return size
  }

  async #writeTail(ordered: readonly StoredZipMember[]): Promise<bigint> {
    const tail = new BatchedTailWriter(this.#io, this.#allocatedLength, FINALIZE_WRITE_BATCH_BYTES)
    const centralStart = tail.offset
    let centralBytes = 0n

    for (const entry of ordered) {
      const zip = entry.zipEntry
      const plan = planStoredZipMember(entry, zip.localHeaderOffset)
      const record = encodeZipCentralDirectoryRecord(plan, zip.crc32!)
      await tail.append(record)
      centralBytes = checkedZipAdd(centralBytes, BigInt(record.byteLength))
    }

    const endBase = {
      entryCount: BigInt(ordered.length),
      centralDirectoryOffset: centralStart,
      centralDirectoryBytes: centralBytes,
    }
    const ends = encodeZipEndRecords({ ...endBase, zip64EndRequired: requiresZip64End(endBase) })
    for (const part of [ends.zip64End, ends.zip64Locator, ends.classicEnd]) {
      if (part !== undefined) await tail.append(part)
    }
    await tail.flush()
    await this.#io.truncate(tail.offset)
    return tail.offset
  }
}

class BatchedTailWriter {
  readonly #io: Pick<NativeObjectIO, 'writeAt'>
  readonly #maxBatchBytes: number
  readonly #pending: Uint8Array[] = []
  #pendingBytes = 0
  #writeOffset: bigint
  #logicalOffset: bigint

  constructor(io: Pick<NativeObjectIO, 'writeAt'>, startOffset: bigint, maxBatchBytes: number) {
    this.#io = io
    this.#writeOffset = startOffset
    this.#logicalOffset = startOffset
    this.#maxBatchBytes = maxBatchBytes
  }

  get offset(): bigint {
    return this.#logicalOffset
  }

  async append(chunk: Uint8Array): Promise<void> {
    if (chunk.byteLength === 0) return
    const nextOffset = checkedZipAdd(this.#logicalOffset, BigInt(chunk.byteLength))
    // Flush before crossing the ceiling so the batch never splits into a trailing remainder RPC.
    if (this.#pendingBytes > 0 && this.#pendingBytes + chunk.byteLength > this.#maxBatchBytes) {
      await this.flush()
    }
    if (chunk.byteLength >= this.#maxBatchBytes) {
      await this.#io.writeAt(this.#writeOffset, chunk)
      this.#writeOffset = nextOffset
      this.#logicalOffset = nextOffset
      return
    }
    this.#pending.push(chunk)
    this.#pendingBytes += chunk.byteLength
    this.#logicalOffset = nextOffset
  }

  async flush(): Promise<void> {
    if (this.#pending.length === 0) return
    const bytes = this.#pending.length === 1
      ? this.#pending[0]!
      : mergeUint8Arrays(this.#pending, this.#pendingBytes)
    const batchLength = BigInt(this.#pendingBytes)
    this.#pending.length = 0
    this.#pendingBytes = 0
    await this.#io.writeAt(this.#writeOffset, bytes)
    this.#writeOffset = checkedZipAdd(this.#writeOffset, batchLength)
  }
}

function mergeUint8Arrays(parts: readonly Uint8Array[], totalBytes: number): Uint8Array {
  const merged = new Uint8Array(totalBytes)
  let cursor = 0
  for (const part of parts) {
    merged.set(part, cursor)
    cursor += part.byteLength
  }
  return merged
}

function buildUpdatedZipFileRecord(
  opened: OpenedProgressiveZipFile,
  ranges: readonly ByteRange[],
  status: 'receiving' | 'completed',
  crc32?: number,
): StoredZipMember {
  const prev = opened.record
  return Object.freeze({
    id: prev.id,
    taskId: prev.taskId,
    fileId: prev.fileId,
    revision: opened.activeRevision,
    ...(opened.activeSourceMetadata === undefined ? {} : { sourceMetadata: opened.activeSourceMetadata }),
    path: prev.path,
    size: prev.size,
    completedRanges: toRangeTuples(ranges),
    status,
    zipEntry: Object.freeze({
      ...prev.zipEntry,
      crcRanges: opened.crcRanges,
      ...(crc32 === undefined ? {} : { crc32 }),
    }),
  })
}

/**
 * Builds a valid partial ZIP Blob from completed entries inside a paused OPFS progressive ZIP
 * without modifying the underlying resumable OPFS file.
 *
 * Exports up to `detachMaxBytes` materialize payload slices off the mutable OPFS File so immediate
 * resume writes or cleanup cannot invalidate an in-flight browser download; larger exports retain
 * zero-copy `File.slice()` references to stay within tab memory budgets.
 */
export async function preparePartialZipExport(
  sourceFile: File,
  files: readonly ReceiveFileRecord[],
  options?: PartialZipOptions,
): Promise<PreparedPartialZip> {
  const detachMaxBytes = options?.detachMaxBytes ?? PARTIAL_ZIP_DETACH_MAX_BYTES
  if (detachMaxBytes < 0n) {
    throw new RangeError('Partial ZIP detach byte limit must be non-negative')
  }
  const signal = options?.signal
  signal?.throwIfAborted()

  const physicalSize = BigInt(sourceFile.size)
  const completed = completedZipMembers(files).filter(row => hasZipPayload(row, physicalSize))
  if (!completed.some(row => row.zipEntry.kind === 'file')) {
    throw new DOMException('No completed files remain in browser storage', 'NotFoundError')
  }

  const detachPayloads = completedPayloadBytes(completed) <= detachMaxBytes

  const parts: BlobPart[] = []
  const centralRecords: Uint8Array<ArrayBuffer>[] = []
  let offset = 0n
  let centralBytes = 0n

  for (const entry of completed) {
    signal?.throwIfAborted()
    const plan = planStoredZipMember(entry, offset)
    parts.push(encodeZipLocalHeader(plan))
    if (entry.zipEntry.kind === 'file' && entry.size > 0n) {
      parts.push(await readPartialPayloadPart(sourceFile, entry, detachPayloads))
    }
    const done = completeZipMember(plan, entry.size, entry.zipEntry.crc32!)
    parts.push(done.descriptor)
    centralRecords.push(done.centralRecord)
    offset = checkedZipAdd(offset, plan.entryStreamBytes)
    centralBytes = checkedZipAdd(centralBytes, BigInt(done.centralRecord.byteLength))
  }

  signal?.throwIfAborted()
  for (const record of centralRecords) parts.push(record)
  const endBase = {
    entryCount: BigInt(completed.length),
    centralDirectoryOffset: offset,
    centralDirectoryBytes: centralBytes,
  }
  const ends = encodeZipEndRecords({ ...endBase, zip64EndRequired: requiresZip64End(endBase) })
  for (const tail of [ends.zip64End, ends.zip64Locator, ends.classicEnd]) {
    if (tail !== undefined) parts.push(tail)
  }
  return {
    blob: new Blob(parts, { type: 'application/zip' }),
    backing: detachPayloads ? 'detached' : 'source-file',
  }
}

function completedPayloadBytes(entries: readonly StoredZipMember[]): bigint {
  let total = 0n
  for (const entry of entries) {
    if (entry.zipEntry.kind === 'file' && entry.size > 0n) {
      total = checkedZipAdd(total, entry.size)
    }
  }
  return total
}

function readPartialPayloadPart(
  sourceFile: File,
  entry: StoredZipMember,
  detach: boolean,
): BlobPart | Promise<ArrayBuffer> {
  const start = bigintToSafeNumber(entry.zipEntry.payloadOffset, 'partial ZIP slice start')
  const end = bigintToSafeNumber(entry.zipEntry.payloadOffset + entry.size, 'partial ZIP slice end')
  const slice = sourceFile.slice(start, end)
  return detach ? slice.arrayBuffer() : slice
}
