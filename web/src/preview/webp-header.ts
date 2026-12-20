import type { ImageHeader, ImageHeaderContinuation } from './image-header'

const WEBP_RIFF_HEADER_BYTES = 12
const WEBP_CHUNK_HEADER_BYTES = 8
const WEBP_VP8X_MIN_PAYLOAD = 10
const WEBP_VP8_MIN_PAYLOAD = 10
const WEBP_VP8L_MIN_PAYLOAD = 5

const WEBP_VP8X_ANIM_FLAG = 0x02
const WEBP_VP8_FRAME_MASK = 0x01
const WEBP_VP8_DIM_MASK = 0x3fff
const WEBP_VP8L_SIG = 0x2f
const WEBP_VP8L_VERSION_SHIFT = 29

const WEBP_ENDED = 'WebP ended before image bitstream'

export type WebpImageHeader = ImageHeader & { readonly mimeType: 'image/webp' }
export type WebpContinuation = Extract<ImageHeaderContinuation, { format: 'webp' }>

export interface WebpValidationPolicy {
  readonly maxWindows: number
  readonly createError: (message: string) => Error
  readonly requireFileSize: (exactSize: bigint) => void
  readonly validateDimensions: (header: WebpImageHeader, exactSize: bigint) => WebpImageHeader
}

interface WalkContext {
  readonly window: Uint8Array
  readonly windowStart: number
  readonly windowEnd: number
  readonly windows: number
  readonly fileEnd: number
  readonly exactSize: bigint
  readonly policy: WebpValidationPolicy
}

type StepOutcome =
  | { readonly done: true; readonly result: WebpImageHeader | WebpContinuation }
  | { readonly done: false; readonly offset: number; readonly canvas: WebpImageHeader | undefined }

/**
 * Walks WebP RIFF chunks past VP8X until the actual VP8 or VP8L bitstream
 * header is verified. Trusting VP8X alone allows a tiny crafted file to bypass
 * decoded-memory caps or smuggle ANIM/ANMF chunks with the VP8X animation bit
 * cleared.
 */
export function walkWebp(
  window: Uint8Array,
  from: WebpContinuation | undefined,
  exactSize: bigint,
  policy: WebpValidationPolicy,
): WebpImageHeader | WebpContinuation {
  policy.requireFileSize(exactSize)
  if (from === undefined) verifyInitialRiff(window, exactSize, policy)

  const windowStart = from?.offset ?? 0
  const ctx: WalkContext = {
    window,
    windowStart,
    windowEnd: windowStart + window.byteLength,
    windows: (from?.windows ?? 0) + 1,
    fileEnd: Number(exactSize),
    exactSize,
    policy,
  }
  let offset = from === undefined ? WEBP_RIFF_HEADER_BYTES : 0
  let canvas = from?.header

  for (;;) {
    const step = stepChunk(ctx, offset, canvas)
    if (step.done) return step.result
    offset = step.offset
    canvas = step.canvas
  }
}

function verifyInitialRiff(
  window: Uint8Array,
  exactSize: bigint,
  policy: WebpValidationPolicy,
): void {
  if (window.byteLength < WEBP_RIFF_HEADER_BYTES + WEBP_CHUNK_HEADER_BYTES) {
    throw policy.createError('WebP header is truncated')
  }
  const declared = BigInt(uint32LittleEndian(window, 4)) + 8n
  if (declared !== exactSize) {
    throw policy.createError('WebP RIFF length does not match the file')
  }
}

function stepChunk(
  ctx: WalkContext,
  offset: number,
  canvas: WebpImageHeader | undefined,
): StepOutcome {
  const chunkAbs = ctx.windowStart + offset
  if (chunkAbs >= ctx.fileEnd) throw ctx.policy.createError(WEBP_ENDED)
  if (offset + WEBP_CHUNK_HEADER_BYTES > ctx.window.byteLength) {
    if (chunkAbs + WEBP_CHUNK_HEADER_BYTES > ctx.fileEnd) {
      throw ctx.policy.createError('WebP chunk header is truncated')
    }
    return { done: true, result: resumeWebp(ctx, chunkAbs, canvas) }
  }

  const chunkType = ascii(ctx.window, offset, offset + 4)
  const chunkLen = uint32LittleEndian(ctx.window, offset + 4)
  const payloadRel = offset + WEBP_CHUNK_HEADER_BYTES
  const payloadEnd = chunkAbs + WEBP_CHUNK_HEADER_BYTES + chunkLen
  // Check unpadded payloadEnd here so an odd-length final bitstream chunk
  // omitting its trailing RIFF pad byte is still accepted; even-byte padding
  // is applied only when advancing to a subsequent chunk.
  if (!Number.isSafeInteger(payloadEnd) || payloadEnd > ctx.fileEnd) {
    throw ctx.policy.createError('WebP chunk extends past the file')
  }

  return dispatchChunk(ctx, chunkType, chunkAbs, payloadRel, chunkLen, payloadEnd, canvas)
}

function dispatchChunk(
  ctx: WalkContext,
  chunkType: string,
  chunkAbs: number,
  payloadRel: number,
  chunkLen: number,
  payloadEnd: number,
  canvas: WebpImageHeader | undefined,
): StepOutcome {
  switch (chunkType) {
    case 'ANIM':
    case 'ANMF':
      throw ctx.policy.createError('Animated WebP preview is not supported')
    case 'VP8X':
      return handleVp8x(ctx, chunkAbs, payloadRel, chunkLen, payloadEnd, canvas)
    case 'VP8 ':
      return { done: true, result: handleVp8(ctx, chunkAbs, payloadRel, chunkLen, canvas) }
    case 'VP8L':
      return { done: true, result: handleVp8l(ctx, chunkAbs, payloadRel, chunkLen, canvas) }
    default: {
      if (chunkAbs === WEBP_RIFF_HEADER_BYTES) {
        throw ctx.policy.createError('Unexpected initial WebP chunk')
      }
      const skipped = skipChunk(ctx, chunkLen, payloadEnd, canvas)
      return typeof skipped === 'number'
        ? { done: false, offset: skipped, canvas }
        : { done: true, result: skipped }
    }
  }
}

function handleVp8x(
  ctx: WalkContext,
  chunkAbs: number,
  payloadRel: number,
  chunkLen: number,
  payloadEnd: number,
  existingCanvas: WebpImageHeader | undefined,
): StepOutcome {
  if (chunkAbs !== WEBP_RIFF_HEADER_BYTES || existingCanvas !== undefined) {
    throw ctx.policy.createError('Unexpected WebP VP8X chunk position')
  }
  if (chunkLen < WEBP_VP8X_MIN_PAYLOAD) {
    throw ctx.policy.createError('WebP VP8X chunk is truncated')
  }
  if (payloadRel + WEBP_VP8X_MIN_PAYLOAD > ctx.window.byteLength) {
    return { done: true, result: resumeWebp(ctx, chunkAbs, existingCanvas) }
  }
  if (((ctx.window[payloadRel] ?? 0) & WEBP_VP8X_ANIM_FLAG) !== 0) {
    throw ctx.policy.createError('Animated WebP preview is not supported')
  }
  const width = uint24LittleEndian(ctx.window, payloadRel + 4) + 1
  const height = uint24LittleEndian(ctx.window, payloadRel + 7) + 1
  // Validate VP8X bounds before spending continuation reads walking past ICCP/ALPH.
  const canvas = ctx.policy.validateDimensions({ mimeType: 'image/webp', width, height }, ctx.exactSize)
  const skipped = skipChunk(ctx, chunkLen, payloadEnd, canvas)
  return typeof skipped === 'number'
    ? { done: false, offset: skipped, canvas }
    : { done: true, result: skipped }
}

function handleVp8(
  ctx: WalkContext,
  chunkAbs: number,
  payloadRel: number,
  chunkLen: number,
  canvas: WebpImageHeader | undefined,
): WebpImageHeader | WebpContinuation {
  if (chunkLen < WEBP_VP8_MIN_PAYLOAD) {
    throw ctx.policy.createError('WebP VP8 bitstream header is truncated')
  }
  if (payloadRel + WEBP_VP8_MIN_PAYLOAD > ctx.window.byteLength) {
    return resumeWebp(ctx, chunkAbs, canvas)
  }
  if (((ctx.window[payloadRel] ?? 0) & WEBP_VP8_FRAME_MASK) !== 0) {
    throw ctx.policy.createError('WebP VP8 frame is not a keyframe')
  }
  if (
    ctx.window[payloadRel + 3] !== 0x9d ||
    ctx.window[payloadRel + 4] !== 0x01 ||
    ctx.window[payloadRel + 5] !== 0x2a
  ) {
    throw ctx.policy.createError('Invalid WebP VP8 frame signature')
  }
  const width = uint16LittleEndian(ctx.window, payloadRel + 6) & WEBP_VP8_DIM_MASK
  const height = uint16LittleEndian(ctx.window, payloadRel + 8) & WEBP_VP8_DIM_MASK
  return finishBitstream(ctx, canvas, width, height)
}

function handleVp8l(
  ctx: WalkContext,
  chunkAbs: number,
  payloadRel: number,
  chunkLen: number,
  canvas: WebpImageHeader | undefined,
): WebpImageHeader | WebpContinuation {
  if (chunkLen < WEBP_VP8L_MIN_PAYLOAD) {
    throw ctx.policy.createError('WebP VP8L bitstream header is truncated')
  }
  if (payloadRel + WEBP_VP8L_MIN_PAYLOAD > ctx.window.byteLength) {
    return resumeWebp(ctx, chunkAbs, canvas)
  }
  if (ctx.window[payloadRel] !== WEBP_VP8L_SIG) {
    throw ctx.policy.createError('Invalid WebP VP8L signature')
  }
  const bits = uint32LittleEndian(ctx.window, payloadRel + 1)
  if ((bits >>> WEBP_VP8L_VERSION_SHIFT) !== 0) {
    throw ctx.policy.createError('Unsupported WebP VP8L version')
  }
  const width = (bits & WEBP_VP8_DIM_MASK) + 1
  const height = ((bits >>> 14) & WEBP_VP8_DIM_MASK) + 1
  return finishBitstream(ctx, canvas, width, height)
}

function finishBitstream(
  ctx: WalkContext,
  canvas: WebpImageHeader | undefined,
  width: number,
  height: number,
): WebpImageHeader {
  if (canvas !== undefined) {
    if (width !== canvas.width || height !== canvas.height) {
      throw ctx.policy.createError('WebP VP8X dimensions do not match its bitstream')
    }
    return canvas
  }
  return ctx.policy.validateDimensions({ mimeType: 'image/webp', width, height }, ctx.exactSize)
}

function skipChunk(
  ctx: WalkContext,
  chunkLen: number,
  payloadEnd: number,
  canvas: WebpImageHeader | undefined,
): number | WebpContinuation {
  const nextAbs = payloadEnd + (chunkLen & 1)
  if (!Number.isSafeInteger(nextAbs) || nextAbs >= ctx.fileEnd) {
    throw ctx.policy.createError(WEBP_ENDED)
  }
  if (nextAbs >= ctx.windowEnd) {
    return resumeWebp(ctx, nextAbs, canvas)
  }
  return nextAbs - ctx.windowStart
}

function resumeWebp(
  ctx: WalkContext,
  offset: number,
  header: WebpImageHeader | undefined,
): WebpContinuation {
  if (ctx.windowEnd >= ctx.fileEnd || offset >= ctx.fileEnd) {
    throw ctx.policy.createError(WEBP_ENDED)
  }
  if (ctx.windows >= ctx.policy.maxWindows) {
    throw ctx.policy.createError('WebP metadata exceeds the preview limit')
  }
  if (offset <= ctx.windowStart) {
    throw ctx.policy.createError('WebP header walk did not advance')
  }
  return Object.freeze({
    format: 'webp' as const,
    offset,
    windows: ctx.windows,
    ...(header === undefined ? {} : { header }),
  })
}

function ascii(bytes: Uint8Array, start: number, end: number): string {
  return String.fromCharCode(...bytes.subarray(start, end))
}

function uint16LittleEndian(bytes: Uint8Array, offset: number): number {
  return (bytes[offset] ?? 0) | ((bytes[offset + 1] ?? 0) << 8)
}

function uint24LittleEndian(bytes: Uint8Array, offset: number): number {
  return (bytes[offset] ?? 0) |
    ((bytes[offset + 1] ?? 0) << 8) |
    ((bytes[offset + 2] ?? 0) << 16)
}

function uint32LittleEndian(bytes: Uint8Array, offset: number): number {
  return new DataView(bytes.buffer, bytes.byteOffset + offset, 4).getUint32(0, true)
}
