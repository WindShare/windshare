import {
  IMAGE_HEADER_WINDOWS,
  ImagePreviewError,
  requirePreviewFileSize,
  validateDimensions,
  type HeaderWindow,
  type ImageHeader,
} from './image-policy'

const WEBP_RIFF_HEADER_BYTES = 12
const WEBP_CHUNK_HEADER_BYTES = 8
// Allow 4 MiB of RIFF headers on each side of the frame. Skipping a large
// payload by length costs the same as skipping an empty chunk.
export const WEBP_MAX_CHUNKS_PER_SCAN = (4 * 1024 * 1024) / WEBP_CHUNK_HEADER_BYTES
const WEBP_VP8X_MIN_PAYLOAD = 10
const WEBP_VP8_MIN_PAYLOAD = 10
const WEBP_VP8L_MIN_PAYLOAD = 5

const WEBP_VP8X_ANIM_FLAG = 0x02
const WEBP_VP8_FRAME_MASK = 0x01
const WEBP_VP8_DIM_MASK = 0x3fff
const WEBP_VP8L_SIG = 0x2f
const WEBP_VP8L_VERSION_SHIFT = 29

const WEBP_ENDED = 'WebP ended before image bitstream'
const WEBP_ANIMATED = 'Animated WebP preview is not supported'

type WebpImageHeader = ImageHeader & { readonly mimeType: 'image/webp' }

// A complete initial sniff always contains the first chunk's dimension fields.
// Only an extended WebP can require another window before its bitstream.
export interface WebpContinuation extends HeaderWindow {
  readonly format: 'webp'
  readonly canvas: WebpImageHeader
}

type WebpCursor = Pick<WebpContinuation, 'offset' | 'canvas'>

interface WebpFrame {
  readonly header: WebpImageHeader
  readonly trailingOffset: number
}

type Chunk =
  | { readonly kind: 'canvas'; readonly header: WebpImageHeader; readonly next: number }
  | { readonly kind: 'bitstream'; readonly header: WebpImageHeader; readonly next: number }
  | { readonly kind: 'skip'; readonly next: number }
  | { readonly kind: 'read-window' }

export function hasWebpSignature(bytes: Uint8Array): boolean {
  return String.fromCharCode(...bytes.subarray(0, 4)) === 'RIFF' &&
    String.fromCharCode(...bytes.subarray(8, WEBP_RIFF_HEADER_BYTES)) === 'WEBP'
}

export function walkWebp(
  window: Uint8Array,
  from: WebpContinuation | undefined,
  exactSize: bigint,
): WebpImageHeader | WebpContinuation {
  const view = new DataView(window.buffer, window.byteOffset, window.byteLength)
  const result = scanToFrame(view, exactSize, from)
  if ('header' in result) return result.header

  const windows = (from?.windows ?? 0) + 1
  if (windows >= IMAGE_HEADER_WINDOWS) throw new ImagePreviewError('WebP metadata exceeds the preview limit')
  return Object.freeze({ format: 'webp', windows, ...result })
}

// Recheck the actual decoder input because earlier ranges may have come from
// different cache entries. Only the buffered file needs a scan past the frame.
export function verifyWebpPayload(bytes: Uint8Array, expected: Pick<ImageHeader, 'width' | 'height'>): void {
  if (!hasWebpSignature(bytes)) throw new ImagePreviewError('Expected a WebP payload')
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  const result = scanToFrame(view, BigInt(view.byteLength))
  if (!('header' in result)) throw new ImagePreviewError(WEBP_ENDED)
  if (result.header.width !== expected.width || result.header.height !== expected.height) {
    throw new ImagePreviewError('WebP payload disagrees with its preview header')
  }
  verifyTrailingChunks(view, result.trailingOffset)
}

function requireChunkBudget(count: number): void {
  if (count > WEBP_MAX_CHUNKS_PER_SCAN) throw new ImagePreviewError('WebP chunk count exceeds the preview limit')
}

function verifyTrailingChunks(view: DataView, offset: number): void {
  let count = 0
  while (offset < view.byteLength) {
    count++
    requireChunkBudget(count)
    const chunk = readChunk(view, offset, view.byteLength)
    if (chunk.kind !== 'skip') throw new ImagePreviewError('Unexpected WebP image chunk after bitstream')
    offset = chunk.next
  }
}

function scanToFrame(view: DataView, exactSize: bigint, from?: WebpCursor): WebpFrame | WebpCursor {
  requirePreviewFileSize(exactSize)
  if (from === undefined) requireRiffSize(view, exactSize)

  const start = from?.offset ?? 0
  const remainingFileBytes = Number(exactSize) - start
  let offset = from === undefined ? WEBP_RIFF_HEADER_BYTES : 0
  let canvas = from?.canvas
  let count = 0
  for (;;) {
    count++
    requireChunkBudget(count)
    const chunk = readChunk(view, offset, remainingFileBytes)
    if (chunk.kind === 'read-window') return nextWebpCursor(start, offset, canvas)
    if (chunk.kind === 'bitstream') {
      return { header: verifyBitstream(canvas, chunk.header, exactSize), trailingOffset: start + chunk.next }
    }
    if (chunk.kind === 'canvas') {
      if (canvas !== undefined) throw new ImagePreviewError('Unexpected WebP VP8X chunk position')
      canvas = validateDimensions(chunk.header, exactSize)
    } else if (canvas === undefined) {
      throw new ImagePreviewError('Unexpected initial WebP chunk')
    }
    offset = chunk.next
  }
}

function nextWebpCursor(start: number, offset: number, canvas: WebpImageHeader | undefined): WebpCursor {
  if (canvas === undefined) throw new ImagePreviewError('WebP header is truncated')
  if (offset <= 0) throw new ImagePreviewError('WebP header walk did not advance')
  return { offset: start + offset, canvas }
}

function requireRiffSize(view: DataView, exactSize: bigint): void {
  if (view.byteLength < WEBP_RIFF_HEADER_BYTES + WEBP_CHUNK_HEADER_BYTES) {
    throw new ImagePreviewError('WebP header is truncated')
  }
  if (view.getUint32(4, true) + 8 !== Number(exactSize)) {
    throw new ImagePreviewError('WebP RIFF length does not match the file')
  }
}

// Keep offsets relative to the current window. A chunk may span the rest of the
// file, but only its framing and the dimension fields have to fit in memory.
function readChunk(view: DataView, offset: number, remainingFileBytes: number): Chunk {
  if (offset >= remainingFileBytes) throw new ImagePreviewError(WEBP_ENDED)
  const payload = offset + WEBP_CHUNK_HEADER_BYTES
  if (payload > remainingFileBytes) throw new ImagePreviewError('WebP chunk header is truncated')
  if (payload > view.byteLength) return { kind: 'read-window' }

  const type = String.fromCharCode(view.getUint8(offset), view.getUint8(offset + 1),
    view.getUint8(offset + 2), view.getUint8(offset + 3))
  const length = view.getUint32(offset + 4, true)
  const end = payload + length
  if (end > remainingFileBytes) throw new ImagePreviewError('WebP chunk extends past the file')
  // Match the native reader's tolerance for a missing final pad byte. Padding
  // matters only when locating the next chunk.
  const next = end + (length & 1)
  return parseChunk(view, type, payload, length, next)
}

function parseChunk(view: DataView, type: string, payload: number, length: number, next: number): Chunk {
  switch (type) {
    case 'ANIM':
    case 'ANMF':
      throw new ImagePreviewError(WEBP_ANIMATED)
    case 'VP8X':
      if (length < WEBP_VP8X_MIN_PAYLOAD) throw new ImagePreviewError('WebP VP8X chunk is truncated')
      if (payload + WEBP_VP8X_MIN_PAYLOAD > view.byteLength) return { kind: 'read-window' }
      return { kind: 'canvas', header: readCanvas(view, payload), next }
    case 'VP8 ':
      if (length < WEBP_VP8_MIN_PAYLOAD) throw new ImagePreviewError('WebP VP8 bitstream header is truncated')
      if (payload + WEBP_VP8_MIN_PAYLOAD > view.byteLength) return { kind: 'read-window' }
      return { kind: 'bitstream', header: readLossy(view, payload), next }
    case 'VP8L':
      if (length < WEBP_VP8L_MIN_PAYLOAD) throw new ImagePreviewError('WebP VP8L bitstream header is truncated')
      if (payload + WEBP_VP8L_MIN_PAYLOAD > view.byteLength) return { kind: 'read-window' }
      return { kind: 'bitstream', header: readLossless(view, payload), next }
    default:
      return { kind: 'skip', next }
  }
}

function readCanvas(view: DataView, payload: number): WebpImageHeader {
  if ((view.getUint8(payload) & WEBP_VP8X_ANIM_FLAG) !== 0) throw new ImagePreviewError(WEBP_ANIMATED)
  return {
    mimeType: 'image/webp',
    width: uint24LittleEndian(view, payload + 4) + 1,
    height: uint24LittleEndian(view, payload + 7) + 1,
  }
}

function uint24LittleEndian(view: DataView, offset: number): number {
  return view.getUint16(offset, true) | (view.getUint8(offset + 2) << 16)
}

function readLossy(view: DataView, payload: number): WebpImageHeader {
  if ((view.getUint8(payload) & WEBP_VP8_FRAME_MASK) !== 0) {
    throw new ImagePreviewError('WebP VP8 frame is not a keyframe')
  }
  if (view.getUint8(payload + 3) !== 0x9d || view.getUint8(payload + 4) !== 0x01 ||
      view.getUint8(payload + 5) !== 0x2a) {
    throw new ImagePreviewError('Invalid WebP VP8 frame signature')
  }
  return {
    mimeType: 'image/webp',
    width: view.getUint16(payload + 6, true) & WEBP_VP8_DIM_MASK,
    height: view.getUint16(payload + 8, true) & WEBP_VP8_DIM_MASK,
  }
}

function readLossless(view: DataView, payload: number): WebpImageHeader {
  if (view.getUint8(payload) !== WEBP_VP8L_SIG) throw new ImagePreviewError('Invalid WebP VP8L signature')
  const bits = view.getUint32(payload + 1, true)
  if ((bits >>> WEBP_VP8L_VERSION_SHIFT) !== 0) throw new ImagePreviewError('Unsupported WebP VP8L version')
  return {
    mimeType: 'image/webp',
    width: (bits & WEBP_VP8_DIM_MASK) + 1,
    height: ((bits >>> 14) & WEBP_VP8_DIM_MASK) + 1,
  }
}

function verifyBitstream(
  canvas: WebpImageHeader | undefined,
  frame: WebpImageHeader,
  exactSize: bigint,
): WebpImageHeader {
  if (canvas === undefined) return validateDimensions(frame, exactSize)
  if (frame.width !== canvas.width || frame.height !== canvas.height) {
    throw new ImagePreviewError('WebP VP8X dimensions do not match its bitstream')
  }
  return canvas
}
