import type { Entry as EditEntry, ISOFile, Movie, MP4BoxBuffer, Sample, Track } from 'mp4box'

import { bigintToSafeNumber, byteRange, type ByteRange } from '../content/geometry'
import { initializeKeyframeFragment } from './mp4box-fragment'

export const VIDEO_EDGE_METADATA_BYTES = 256 * 1024
export const VIDEO_METADATA_BYTES = 4 * 1024 * 1024
export const VIDEO_SAMPLE_BYTES = 8 * 1024 * 1024
export const VIDEO_DECODED_BYTES = 128 * 1024 * 1024
export const VIDEO_MAXIMUM_DIMENSION = 8_192
export const VIDEO_MAXIMUM_SECONDS = 24 * 60 * 60
export const VIDEO_MAXIMUM_SAMPLES = 1_000_000

const TOP_LEVEL_BOX_LIMIT = 64
const MP4_HEADER_BYTES = 16
const EMPTY_EDIT_MEDIA_TIME = -1
const SUPPORTED_VIDEO_CODEC = /^(?:avc1|avc3|hvc1|hev1|vp09|av01)\./u
const METADATA_RANGE_LABEL = 'MP4 metadata range'
const SAMPLE_RANGE_LABEL = 'Video sample range'

export interface PreviewRangeSource {
  readonly exactSize: bigint
  read(range: ByteRange, signal: AbortSignal): Promise<Uint8Array<ArrayBuffer>>
}

export interface Mp4Metadata {
  readonly durationSeconds: number
  readonly width: number
  readonly height: number
  readonly codec: string
  readonly mimeType: string
}

export interface Mp4Segment {
  readonly bytes: Blob
  // The selected keyframe on the source clip's edit-list presentation timeline.
  readonly keyframeSeconds: number
  // The independent one-sample decoder timeline starts at zero; source edits
  // and composition offsets belong only to keyframeSeconds.
  readonly decodeSeconds: number
}

interface MetadataPart {
  readonly start: number
  readonly data: Uint8Array<ArrayBuffer>
}

interface BoxLocation {
  readonly start: number
  readonly end: number
}

interface TopLevelBox extends BoxLocation {
  readonly type: string
}

// A sync sample and its position on the presentation timeline, in
// track-timescale ticks.
interface PresentedKeyframe {
  readonly index: number
  readonly ticks: number
}

// Keep the edit boundaries in movie time until all contiguous media is joined.
interface MediaInterval {
  readonly mediaStartTicks: number
  readonly startMovieTicks: number
  endMovieTicks: number
}

// All three coordinates use track ticks. The source cut is independent of
// the delay before the clip appears on the presentation timeline.
interface PresentationWindow {
  readonly mediaStartTicks: number
  readonly mediaEndExclusiveTicks: number
  readonly presentationStartTicks: number
}

interface ParsedMetadata {
  readonly metadata: Mp4Metadata
  readonly trackId: number
  readonly timescale: number
  readonly keyframes: readonly PresentedKeyframe[]
  readonly parts: readonly MetadataPart[]
}

// 'no-movie-box': the top-level scan reached EOF without any moov box, i.e. the file
// carries no movie metadata at all (HEIF/AVIF still images look like this).
export type VideoPreviewFailure = 'no-movie-box'

export class VideoPreviewError extends Error {
  readonly failure: VideoPreviewFailure | undefined

  constructor(message: string, options?: ErrorOptions & { readonly failure?: VideoPreviewFailure }) {
    super(message, options)
    this.name = 'VideoPreviewError'
    this.failure = options?.failure
  }
}

export class Mp4RangePreview {
  readonly metadata: Mp4Metadata
  readonly #source: PreviewRangeSource
  readonly #trackId: number
  readonly #timescale: number
  readonly #keyframes: readonly PresentedKeyframe[]
  readonly #parts: readonly MetadataPart[]

  private constructor(source: PreviewRangeSource, parsed: ParsedMetadata) {
    this.#source = source
    this.metadata = parsed.metadata
    this.#trackId = parsed.trackId
    this.#timescale = parsed.timescale
    this.#keyframes = parsed.keyframes
    this.#parts = parsed.parts
  }

  static async open(source: PreviewRangeSource, signal: AbortSignal): Promise<Mp4RangePreview> {
    signal.throwIfAborted()
    if (source.exactSize < 16n) throw new VideoPreviewError('MP4 file is too small')
    const parsed = await parseMetadata(source, signal)
    return new Mp4RangePreview(source, parsed)
  }

  async segmentAt(seconds: number, signal: AbortSignal): Promise<Mp4Segment> {
    signal.throwIfAborted()
    if (!Number.isFinite(seconds) || seconds < 0 || seconds > this.metadata.durationSeconds) {
      throw new VideoPreviewError('Video seek is outside the authenticated duration')
    }
    const file = await metadataFile(this.#parts)
    const info = requireMovie(file)
    const track = requireTrack(info, this.#trackId)
    const keyframe = this.#keyframeAt(seconds)
    const sample = requireSample(file.getTrackSamplesInfo(track.id), keyframe.index, this.#source.exactSize)
    const initialization = initializeKeyframeFragment(file, track.id, keyframe.index)
    if (initialization === undefined || initialization.byteLength > VIDEO_METADATA_BYTES) {
      throw new VideoPreviewError('MP4 initialization segment exceeds the preview limit')
    }
    const keyframeSeconds = keyframe.ticks / this.#timescale
    const sampleData = await readExact(
      this.#source,
      sample.offset,
      sample.offset + sample.size,
      signal,
      SAMPLE_RANGE_LABEL,
    )
    const segmentController = new AbortController()
    const unlink = forwardAbort(signal, segmentController)
    const segmentPromise = nextSegment(file, track.id, segmentController.signal)
    try {
      file.start()
      appendPart(file, { start: sample.offset, data: sampleData })
      file.flush()
      const segment = await segmentPromise
      const total = initialization.byteLength + segment.byteLength
      if (total > VIDEO_METADATA_BYTES + VIDEO_SAMPLE_BYTES) {
        throw new VideoPreviewError('Video preview segment exceeds its memory limit')
      }
      return Object.freeze({
        bytes: new Blob([initialization, segment], { type: 'video/mp4' }),
        keyframeSeconds,
        decodeSeconds: 0,
      })
    } finally {
      unlink()
      segmentController.abort(new DOMException('Video segment operation settled', 'AbortError'))
      file.stop()
      await segmentPromise.catch(() => undefined)
    }
  }

  // The last keyframe presented at or before the target tick. Head-trimmed
  // copies (`-ss … -c copy`) keep the keyframe before the cut and hide it with
  // the edit list, so a target before the first visible keyframe uses that
  // keyframe, which is later than the target. The list is never empty: open
  // rejects a file without a usable keyframe.
  #keyframeAt(seconds: number): PresentedKeyframe {
    const targetTicks = Math.round(seconds * this.#timescale)
    let low = 0
    let high = this.#keyframes.length - 1
    while (low < high) {
      const middle = Math.ceil((low + high) / 2)
      if (this.#keyframes[middle]!.ticks <= targetTicks) low = middle
      else high = middle - 1
    }
    return this.#keyframes[low]!
  }
}

async function parseMetadata(
  source: PreviewRangeSource,
  signal: AbortSignal,
): Promise<ParsedMetadata> {
  const size = bigintToSafeNumber(source.exactSize, 'video file size')
  const headEnd = Math.min(size, VIDEO_EDGE_METADATA_BYTES)
  // Keep head and tail disjoint so medium files (256..512 KiB) never reread overlapping bytes.
  const tailStart = Math.max(headEnd, size - VIDEO_EDGE_METADATA_BYTES)
  const head = await readExact(source, 0, headEnd, signal)
  const windows: MetadataPart[] = [{ start: 0, data: head }]
  const loadTail = async (): Promise<void> => {
    if (tailStart >= size || windows.length > 1) return
    windows.push({ start: tailStart, data: await readExact(source, tailStart, size, signal) })
  }
  const moov = await locateMoov(source, windows, tailStart, loadTail, signal)
  if (moov.end - moov.start > VIDEO_METADATA_BYTES) {
    throw new VideoPreviewError('MP4 metadata exceeds the preview limit')
  }
  const prefixEnd = Math.min(head.byteLength, moov.start)
  const parts: MetadataPart[] = contains(windows[0]!, moov)
    ? [{ start: 0, data: head }]
    : [
        ...(prefixEnd === 0 ? [] : [{ start: 0, data: head.slice(0, prefixEnd) }]),
        { start: moov.start, data: await bytesAt(source, windows, moov.start, moov.end, signal) },
      ]
  const file = await metadataFile(parts)
  const info = requireMovie(file)
  const track = requireVideoTrack(info)
  validateTrack(track)
  const clip = presentationWindow(track)
  const keyframes = indexKeyframes(file.getTrackSamplesInfo(track.id), source.exactSize, clip)
  return Object.freeze({
    trackId: track.id,
    timescale: track.timescale,
    keyframes,
    parts: Object.freeze(parts.map((part) => Object.freeze({
      start: part.start,
      data: part.data.slice(),
    }))),
    metadata: Object.freeze({
      durationSeconds: track.movie_duration / track.movie_timescale,
      width: track.video!.width,
      height: track.video!.height,
      codec: track.codec,
      mimeType: `video/mp4; codecs="${track.codec}"`,
    }),
  })
}

async function locateMoov(
  source: PreviewRangeSource,
  windows: readonly MetadataPart[],
  tailStart: number,
  loadTail: () => Promise<void>,
  signal: AbortSignal,
): Promise<BoxLocation> {
  const size = bigintToSafeNumber(source.exactSize, 'video file size')
  let offset = 0
  let sawFtyp = false
  for (let count = 0; count < TOP_LEVEL_BOX_LIMIT && offset < size; count += 1) {
    const headerEnd = Math.min(size, offset + MP4_HEADER_BYTES)
    // Defer the tail probe until the box walk actually reaches the tail edge so
    // faststart MP4s and still-image containers never fetch the end of the file.
    if (headerEnd > tailStart) await loadTail()
    const header = await bytesAt(source, windows, offset, headerEnd, signal)
    const box = decodeTopLevelBox(header, offset, size)
    if (count === 0 && (box.type !== 'ftyp' || box.end - box.start < 16)) {
      throw new VideoPreviewError('MP4 does not begin with a valid file type box')
    }
    if (box.type === 'ftyp') sawFtyp = true
    if (box.type === 'moov') {
      if (!sawFtyp) throw new VideoPreviewError('MP4 metadata precedes its file type box')
      return { start: box.start, end: box.end }
    }
    offset = box.end
  }
  // Tag only a scan that walked every top-level box to EOF; stopping at the box
  // limit with bytes left proves nothing about a later moov.
  throw new VideoPreviewError(
    'MP4 metadata was not found within the bounded box scan',
    offset >= size ? { failure: 'no-movie-box' } : undefined,
  )
}

function decodeTopLevelBox(header: Uint8Array, offset: number, fileSize: number): TopLevelBox {
  if (header.byteLength < 8) throw new VideoPreviewError('MP4 top-level box header is truncated')
  const size32 = uint32(header, 0)
  let headerSize = 8
  let boxSize = size32 === 0 ? fileSize - offset : size32
  if (size32 === 1) {
    if (header.byteLength < 16) throw new VideoPreviewError('MP4 extended box header is truncated')
    headerSize = 16
    boxSize = uint64Safe(header, 8)
  }
  if (!Number.isSafeInteger(boxSize) || boxSize < headerSize || offset + boxSize > fileSize) {
    throw new VideoPreviewError('MP4 top-level box has an invalid size')
  }
  return { type: ascii(header, 4, 8), start: offset, end: offset + boxSize }
}

async function metadataFile(parts: readonly MetadataPart[]): Promise<ISOFile<number, unknown>> {
  const { createFile } = await import('mp4box')
  const file = createFile(true) as ISOFile<number, unknown>
  // MP4Box only marks metadata ready while dispatching onReady; registering the
  // callback is therefore part of parser initialization, not an observer detail.
  file.onReady = () => undefined
  for (const part of parts) appendPart(file, part)
  return file
}

function appendPart(file: ISOFile<number, unknown>, part: MetadataPart): void {
  const buffer = part.data.slice().buffer as MP4BoxBuffer
  buffer.fileStart = part.start
  try {
    file.appendBuffer(buffer)
  } catch (cause) {
    throw new VideoPreviewError('MP4 parser rejected a bounded byte range', { cause })
  }
}

function requireMovie(file: ISOFile<number, unknown>): Movie {
  if (!file.readySent) throw new VideoPreviewError('MP4 metadata is incomplete')
  return file.getInfo()
}

function requireVideoTrack(info: Movie): Track {
  if (info.videoTracks.length !== 1) {
    throw new VideoPreviewError('MP4 preview requires exactly one video track')
  }
  return info.videoTracks[0]!
}

function requireTrack(info: Movie, trackId: number): Track {
  const track = info.videoTracks.find((candidate) => candidate.id === trackId)
  if (track === undefined) throw new VideoPreviewError('MP4 video track identity changed')
  return track
}

function validateTrack(track: Track): void {
  const width = track.video?.width ?? 0
  const height = track.video?.height ?? 0
  if (!SUPPORTED_VIDEO_CODEC.test(track.codec) ||
      !Number.isSafeInteger(track.movie_duration) || track.movie_duration <= 0 ||
      !Number.isSafeInteger(track.movie_timescale) || track.movie_timescale <= 0 ||
      !Number.isSafeInteger(track.timescale) || track.timescale <= 0 ||
      track.movie_duration > VIDEO_MAXIMUM_SECONDS * track.movie_timescale) {
    throw new VideoPreviewError('MP4 codec or duration is outside the preview policy')
  }
  if (!Number.isSafeInteger(width) || !Number.isSafeInteger(height) || width <= 0 || height <= 0 ||
      width > VIDEO_MAXIMUM_DIMENSION || height > VIDEO_MAXIMUM_DIMENSION ||
      BigInt(width) * BigInt(height) * 4n > BigInt(VIDEO_DECODED_BYTES)) {
    throw new VideoPreviewError('Video dimensions exceed the decoded-frame limit')
  }
}

function requireMediaEdit(edit: EditEntry, track: Track, index: number): void {
  if (edit.media_rate_integer !== 1 || edit.media_rate_fraction !== 0) {
    throw new VideoPreviewError('MP4 preview requires normal-speed media edits', { cause: { index, edit } })
  }
  if (!Number.isSafeInteger(edit.media_time) || edit.media_time < 0 ||
      edit.media_time > VIDEO_MAXIMUM_SECONDS * track.timescale || edit.segment_duration === 0) {
    throw new VideoPreviewError('MP4 media edit timing exceeds the preview limits', { cause: { index, edit } })
  }
}

function continuousMediaInterval(track: Track): MediaInterval {
  const edits = track.edits ?? []
  if (edits.length === 0) return { mediaStartTicks: 0, startMovieTicks: 0, endMovieTicks: track.movie_duration }

  let interval: MediaInterval | undefined
  let movieTicks = 0
  for (const [index, edit] of edits.entries()) {
    const startMovieTicks = movieTicks
    movieTicks += edit.segment_duration
    if (!Number.isSafeInteger(movieTicks) || edit.segment_duration < 0) {
      throw new VideoPreviewError('MP4 edit list timing exceeds the preview limits', {
        cause: { index, startMovieTicks, duration: edit.segment_duration },
      })
    }
    if (edit.media_time === EMPTY_EDIT_MEDIA_TIME) continue
    requireMediaEdit(edit, track, index)
    if (interval === undefined) {
      interval = { mediaStartTicks: edit.media_time, startMovieTicks, endMovieTicks: movieTicks }
      continue
    }

    // Both clocks must join exactly. Rounding each edit to a track tick could
    // hide a small source jump or overlap and expose a frame across the cut.
    if (startMovieTicks !== interval.endMovieTicks ||
        BigInt(edit.media_time - interval.mediaStartTicks) * BigInt(track.movie_timescale) !==
        BigInt(startMovieTicks - interval.startMovieTicks) * BigInt(track.timescale)) {
      throw new VideoPreviewError('MP4 preview requires a continuous media interval', {
        cause: { index, edit, startMovieTicks, interval },
      })
    }
    interval.endMovieTicks = movieTicks
  }
  if (interval === undefined) {
    throw new VideoPreviewError('MP4 edit list contains no media', { cause: { editCount: edits.length } })
  }
  return interval
}

function presentationWindow(track: Track): PresentationWindow {
  const { mediaStartTicks, startMovieTicks, endMovieTicks } = continuousMediaInterval(track)
  const visibleEndMovieTicks = Math.min(endMovieTicks, track.movie_duration)
  if (startMovieTicks >= visibleEndMovieTicks) {
    throw new VideoPreviewError('MP4 media starts outside the track duration', {
      cause: { startMovieTicks, movieDuration: track.movie_duration },
    })
  }

  // Chromium rounds the combined delay to the nearest track tick. For an
  // exclusive end, ceil preserves every integer CTS strictly before the cut.
  // The products can exceed Number precision even for a bounded clip.
  const trackScale = BigInt(track.timescale)
  const movieScale = BigInt(track.movie_timescale)
  const ceilTrackTicks = (movieTicks: number) =>
    Number((BigInt(movieTicks) * trackScale + movieScale - 1n) / movieScale)
  const presentationStartTicks = Number((BigInt(startMovieTicks) * trackScale + movieScale / 2n) / movieScale)
  // Rounding the delay can move a frame across either cut. A trailing gap
  // extends the seek range but must never extend the visible media interval.
  const sourceSpan = ceilTrackTicks(visibleEndMovieTicks - startMovieTicks)
  const presentationSpan = ceilTrackTicks(visibleEndMovieTicks) - presentationStartTicks
  return {
    mediaStartTicks,
    mediaEndExclusiveTicks: mediaStartTicks + Math.min(sourceSpan, presentationSpan),
    presentationStartTicks,
  }
}

function indexKeyframes(
  samples: readonly Sample[],
  exactSize: bigint,
  clip: PresentationWindow,
): readonly PresentedKeyframe[] {
  if (samples.length === 0 || samples.length > VIDEO_MAXIMUM_SAMPLES) {
    throw new VideoPreviewError('MP4 sample count exceeds the preview limit')
  }
  const keyframes: PresentedKeyframe[] = []
  for (let index = 0; index < samples.length; index++) {
    const sample = requireSample(samples, index, exactSize)
    if (!sample.is_sync || sample.cts < clip.mediaStartTicks || sample.cts >= clip.mediaEndExclusiveTicks) continue
    const ticks = sample.cts - clip.mediaStartTicks + clip.presentationStartTicks
    keyframes.push(Object.freeze({ index, ticks }))
  }
  if (keyframes.length === 0) {
    throw new VideoPreviewError('MP4 has no keyframe on its presentation timeline', {
      cause: { ...clip, timescale: samples[0]!.timescale },
    })
  }
  keyframes.sort((left, right) => left.ticks - right.ticks)
  return Object.freeze(keyframes)
}

function requireSample(samples: readonly Sample[], index: number, exactSize: bigint): Sample {
  const sample = samples[index]
  if (sample === undefined || !Number.isSafeInteger(sample.offset) || !Number.isSafeInteger(sample.size) ||
      sample.offset < 0 || sample.size <= 0 || sample.size > VIDEO_SAMPLE_BYTES ||
      BigInt(sample.offset) + BigInt(sample.size) > exactSize ||
      !Number.isSafeInteger(sample.cts) ||
      !Number.isSafeInteger(sample.dts) || sample.dts < 0 ||
      !Number.isSafeInteger(sample.duration) || sample.duration < 0 ||
      !Number.isSafeInteger(sample.timescale) || sample.timescale <= 0) {
    throw new VideoPreviewError('MP4 sample geometry exceeds the preview limits')
  }
  // Signed ctts v1 offsets can put leading frames before zero. Only the
  // final sample can have zero duration: earlier deltas must advance DTS.
  const maximumTicks = BigInt(VIDEO_MAXIMUM_SECONDS) * BigInt(sample.timescale)
  const cts = BigInt(sample.cts)
  if ((sample.duration === 0 && index !== samples.length - 1) ||
      cts < -maximumTicks || cts + BigInt(sample.duration) > maximumTicks) {
    throw new VideoPreviewError('MP4 sample timing exceeds the preview limits', {
      cause: { index, sampleCount: samples.length, cts: sample.cts, duration: sample.duration, timescale: sample.timescale },
    })
  }
  return sample
}

function nextSegment(
  file: ISOFile<number, unknown>,
  trackId: number,
  signal: AbortSignal,
): Promise<ArrayBuffer> {
  signal.throwIfAborted()
  return new Promise<ArrayBuffer>((resolve, reject) => {
    const aborted = () => {
      file.stop()
      reject(signal.reason ?? new DOMException('Video seek aborted', 'AbortError'))
    }
    signal.addEventListener('abort', aborted, { once: true })
    file.onError = (module, message) => {
      signal.removeEventListener('abort', aborted)
      reject(new VideoPreviewError(`MP4 ${module} error: ${message}`))
    }
    file.onSegment = (id, _user, buffer) => {
      if (id !== trackId) return
      signal.removeEventListener('abort', aborted)
      resolve(buffer)
    }
  })
}

async function bytesAt(
  source: PreviewRangeSource,
  windows: readonly MetadataPart[],
  start: number,
  end: number,
  signal: AbortSignal,
): Promise<Uint8Array<ArrayBuffer>> {
  const wanted = { start, end }
  const full = windows.find((candidate) => contains(candidate, wanted))
  if (full !== undefined) return full.data.slice(start - full.start, end - full.start)
  const overlapping = windows
    .filter((part) => part.start < end && part.start + part.data.byteLength > start)
    .sort((left, right) => left.start - right.start)
  if (overlapping.length === 0) return readExact(source, start, end, signal)
  // Reuse any overlapping edge windows so already-downloaded metadata bytes are not reread.
  const output = new Uint8Array(end - start)
  let cursor = start
  for (const part of overlapping) {
    const partEnd = part.start + part.data.byteLength
    if (partEnd <= cursor) continue
    if (part.start > cursor) {
      output.set(await readExact(source, cursor, part.start, signal), cursor - start)
      cursor = part.start
    }
    const copyEnd = Math.min(end, partEnd)
    output.set(part.data.subarray(cursor - part.start, copyEnd - part.start), cursor - start)
    cursor = copyEnd
  }
  if (cursor < end) output.set(await readExact(source, cursor, end, signal), cursor - start)
  return output
}

async function readExact(
  source: PreviewRangeSource,
  start: number,
  end: number,
  signal: AbortSignal,
  label = METADATA_RANGE_LABEL,
): Promise<Uint8Array<ArrayBuffer>> {
  const data = await source.read(byteRange(BigInt(start), BigInt(end)), signal)
  if (data.byteLength !== end - start) {
    throw new VideoPreviewError(`${label} was not read exactly`)
  }
  return data
}

function contains(part: MetadataPart, range: BoxLocation): boolean {
  return part.start <= range.start && part.start + part.data.byteLength >= range.end
}

function ascii(bytes: Uint8Array, start: number, end: number): string {
  return String.fromCharCode(...bytes.subarray(start, end))
}

function uint32(bytes: Uint8Array, offset: number): number {
  return new DataView(bytes.buffer, bytes.byteOffset + offset, 4).getUint32(0, false)
}

function uint64Safe(bytes: Uint8Array, offset: number): number {
  const value = new DataView(bytes.buffer, bytes.byteOffset + offset, 8).getBigUint64(0, false)
  if (value > BigInt(Number.MAX_SAFE_INTEGER)) {
    throw new VideoPreviewError('MP4 box size exceeds browser integer precision')
  }
  return Number(value)
}

function forwardAbort(signal: AbortSignal, controller: AbortController): () => void {
  const abort = () => controller.abort(signal.reason ?? new DOMException('Video seek aborted', 'AbortError'))
  signal.addEventListener('abort', abort, { once: true })
  if (signal.aborted) abort()
  return () => signal.removeEventListener('abort', abort)
}
