import { describe, expect, it } from 'vitest'

import {
  continueImageHeader,
  sniffImageHeader,
  IMAGE_DECODED_BYTES,
  IMAGE_FILE_BYTES,
  IMAGE_HEADER_BYTES,
  ImagePreviewError,
  IMAGE_HEADER_WINDOWS,
  isImageHeaderContinuation,
} from '../../src/preview/image-header'

function writeUint32(bytes: Uint8Array, offset: number, value: number): void {
  new DataView(bytes.buffer).setUint32(offset, value, false)
}

function png(width: number, height: number, animated = false): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(animated ? 53 : 41)
  bytes.set([137, 80, 78, 71, 13, 10, 26, 10])
  writeUint32(bytes, 8, 13)
  bytes.set([73, 72, 68, 82], 12)
  writeUint32(bytes, 16, width)
  writeUint32(bytes, 20, height)
  let offset = 33
  if (animated) {
    writeUint32(bytes, offset, 0)
    bytes.set([97, 99, 84, 76], offset + 4)
    offset += 12
  }
  // The IDAT body is intentionally absent: header sniffing must not require it.
  writeUint32(bytes, offset, 1_000_000)
  bytes.set([73, 68, 65, 84], offset + 4)
  return bytes
}

function webpAnimated(): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(30)
  bytes.set([82, 73, 70, 70])
  new DataView(bytes.buffer).setUint32(4, 22, true)
  bytes.set([87, 69, 66, 80, 86, 80, 56, 88], 8)
  new DataView(bytes.buffer).setUint32(16, 10, true)
  bytes[20] = 0x02
  return bytes
}

// Simple-format WebP stores the whole bitstream in its first chunk, so only the
// bounded prefix is materialized, as the preview runtime does.
function simpleWebpPrefix(kind: 'VP8 ' | 'VP8L', exactSize: number, chunkLength = exactSize - 20) {
  const bytes = new Uint8Array(IMAGE_HEADER_BYTES)
  const view = new DataView(bytes.buffer)
  bytes.set([82, 73, 70, 70])
  view.setUint32(4, exactSize - 8, true)
  bytes.set([87, 69, 66, 80, ...Array.from(kind, (char) => char.charCodeAt(0))], 8)
  view.setUint32(16, chunkLength, true)
  if (kind === 'VP8 ') {
    bytes.set([0x9d, 0x01, 0x2a], 23)
    view.setUint16(26, 1024, true)
    view.setUint16(28, 768, true)
  } else {
    bytes[20] = 0x2f
    view.setUint32(21, (1024 - 1) | ((768 - 1) << 14), true)
  }
  return { bytes, exactSize: BigInt(exactSize) }
}

const JPEG_MAXIMUM_SEGMENT = 0xffff

// Camera JPEGs carry EXIF previews, MPF and ICC segments ahead of the frame.
function jpegFile(metadataLengths: readonly number[], fill = 0): Uint8Array<ArrayBuffer> {
  const metadata = metadataLengths.reduce((total, length) => total + 2 + length, 0)
  const bytes = new Uint8Array(2 + metadata + fill + 2 + 17 + 2)
  const view = new DataView(bytes.buffer)
  bytes.set([0xff, 0xd8])
  let offset = 2
  for (const length of metadataLengths) {
    bytes.set([0xff, 0xe1], offset)
    view.setUint16(offset + 2, length, false)
    offset += 2 + length
  }
  bytes.fill(0xff, offset, offset + fill)
  offset += fill
  bytes.set([0xff, 0xc0], offset)
  view.setUint16(offset + 2, 17, false)
  view.setUint16(offset + 5, 768, false)
  view.setUint16(offset + 7, 1024, false)
  bytes.set([0xff, 0xda], offset + 19)
  return bytes
}

// Encoders put iCCP, iTXt XMP and C2PA (caBX) chunks between IHDR and IDAT;
// `extras` follow them, so an APNG acTL may sit past the first sniff window.
function pngFile(metadataLengths: readonly number[], extras: readonly string[] = []): Uint8Array<ArrayBuffer> {
  const chunks = [...metadataLengths.map((length) => ['iTXt', length] as const), ...extras.map((type) => [type, 0] as const)]
  const metadata = chunks.reduce((total, [, length]) => total + 12 + length, 0)
  const bytes = new Uint8Array(33 + metadata + 8)
  bytes.set(png(4000, 3000).subarray(0, 33))
  let offset = 33
  for (const [type, length] of chunks) {
    writeUint32(bytes, offset, length)
    bytes.set(Array.from(type, (char) => char.charCodeAt(0)), offset + 4)
    offset += 12 + length
  }
  writeUint32(bytes, offset, 0)
  bytes.set([73, 68, 65, 84], offset + 4)
  return bytes
}

// Mirrors the preview runtime: each step reads one bounded window.
function sniffWindows(file: Uint8Array, exactSize = BigInt(file.byteLength)) {
  let sniffed = sniffImageHeader(file.subarray(0, IMAGE_HEADER_BYTES), exactSize)
  const windows = [0]
  while (isImageHeaderContinuation(sniffed)) {
    windows.push(sniffed.offset)
    const window = file.subarray(sniffed.offset, sniffed.offset + IMAGE_HEADER_BYTES)
    sniffed = continueImageHeader(window, sniffed, exactSize)
  }
  return { header: sniffed, windows }
}

describe('bounded image header policy', () => {
  it('accepts a static PNG without reading its encoded payload', () => {
    expect(sniffImageHeader(png(320, 200), 1_000_041n)).toEqual({
      mimeType: 'image/png',
      width: 320,
      height: 200,
    })
  })

  it('rejects animation and decoded-memory bombs before browser decode', () => {
    expect(() => sniffImageHeader(png(10, 10, true), 53n))
      .toThrowError(new ImagePreviewError('Animated PNG preview is not supported'))
    const side = Math.floor(Math.sqrt(IMAGE_DECODED_BYTES / 4)) + 1
    expect(() => sniffImageHeader(png(side, side), 41n))
      .toThrow('decoded-memory limit')
    expect(() => sniffImageHeader(webpAnimated(), 30n))
      .toThrow('Animated WebP')
  })

  it('rejects a WebP whose authenticated file size disagrees with RIFF', () => {
    expect(() => sniffImageHeader(webpAnimated(), 31n)).toThrow('RIFF length')
  })

  it('reads simple-format WebP dimensions when the bitstream exceeds the sniff', () => {
    const exactSize = 4 * IMAGE_HEADER_BYTES
    for (const kind of ['VP8 ', 'VP8L'] as const) {
      // An odd chunk length ends with a RIFF pad byte at the end of the file.
      for (const chunkLength of [exactSize - 20, exactSize - 21]) {
        const { bytes } = simpleWebpPrefix(kind, exactSize, chunkLength)
        expect(sniffImageHeader(bytes, BigInt(exactSize)))
          .toEqual({ mimeType: 'image/webp', width: 1024, height: 768 })
      }
    }
  })

  it('rejects a simple-format WebP without a bitstream signature', () => {
    for (const [kind, signatureOffset] of [['VP8 ', 23], ['VP8L', 20]] as const) {
      const { bytes, exactSize } = simpleWebpPrefix(kind, 4 * IMAGE_HEADER_BYTES)
      bytes[signatureOffset] = 0
      expect(() => sniffImageHeader(bytes, exactSize)).toThrow(ImagePreviewError)
    }
  })

  it('rejects a WebP chunk that claims bytes beyond the file', () => {
    const exactSize = 4 * IMAGE_HEADER_BYTES
    const { bytes } = simpleWebpPrefix('VP8 ', exactSize, exactSize)
    expect(() => sniffImageHeader(bytes, BigInt(exactSize))).toThrow('extends past the file')
  })

  it('resumes a JPEG walk past metadata segments larger than the sniff', () => {
    const { header, windows } = sniffWindows(jpegFile([JPEG_MAXIMUM_SEGMENT, JPEG_MAXIMUM_SEGMENT]))
    expect(header).toEqual({ mimeType: 'image/jpeg', width: 1024, height: 768 })
    // Segment payloads are skipped by length, never read.
    expect(windows).toEqual([0, 2 + 2 + JPEG_MAXIMUM_SEGMENT, 2 + 2 * (2 + JPEG_MAXIMUM_SEGMENT)])
  })

  it('reads a JPEG frame header that straddles a sniff window boundary', () => {
    const frameStart = IMAGE_HEADER_BYTES - 12
    for (let shift = 0; shift <= 12; shift += 1) {
      const { header } = sniffWindows(jpegFile([frameStart + shift - 4]))
      expect(header).toEqual({ mimeType: 'image/jpeg', width: 1024, height: 768 })
    }
    // Fill bytes before a marker may also cross the boundary.
    for (const fill of [1, 12, 13, 14]) {
      const { header } = sniffWindows(jpegFile([frameStart - 4], fill))
      expect(header).toEqual({ mimeType: 'image/jpeg', width: 1024, height: 768 })
    }
  })

  it('rejects a JPEG segment that claims bytes beyond the file', () => {
    const file = jpegFile([JPEG_MAXIMUM_SEGMENT])
    const truncated = file.subarray(0, JPEG_MAXIMUM_SEGMENT)
    expect(() => sniffWindows(truncated)).toThrow('JPEG ended before its frame header')
    expect(() => sniffWindows(file.subarray(0, file.byteLength - 21)))
      .toThrow('JPEG ended before its frame header')
  })

  it('rejects malformed JPEG markers lacking 0xFF prefix or invalid before SOF', () => {
    const fake1x1 = [0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01, 0x00, 0x01, 0x01, 0x01, 0x11, 0x00]
    const realBomb = [
      0xff, 0xc0, 0x00, 0x11, 0x08, 0xff, 0xff, 0xff, 0xff,
      0x03, 0x01, 0x11, 0x00, 0x02, 0x11, 0x00, 0x03, 0x11, 0x00,
      0xff, 0xda, 0x00, 0x0c, 0x03, 0x01, 0x00, 0x02, 0x00, 0x03, 0x00, 0x00, 0x3f, 0x00,
    ]

    // Missing 0xFF prefix ahead of a crafted 1x1 SOF0 masking a 65535x65535 frame.
    const missingPrefix = Uint8Array.from([0xff, 0xd8, ...fake1x1.slice(1), ...realBomb])
    expect(() => sniffWindows(missingPrefix)).toThrow(ImagePreviewError)

    // 0xFF 0x00 byte-stuffing masquerading as a segment hiding the real SOF0+SOS.
    const stuffedLen = 2 + realBomb.length
    const stuffed = Uint8Array.from([
      0xff, 0xd8, 0xff, 0x00, (stuffedLen >> 8) & 0xff, stuffedLen & 0xff, ...realBomb, ...fake1x1,
    ])
    expect(() => sniffWindows(stuffed)).toThrow(ImagePreviewError)

    // Duplicate SOI (0xD8), TEM (0x01), and RST0..7 (0xD0..0xD7) before SOF.
    for (const marker of [0xd8, 0x01, 0xd0, 0xd7]) {
      const crafted = marker === 0xd8
        ? Uint8Array.from([0xff, 0xd8, 0xff, 0xd8, 0x00, 0x02, ...fake1x1])
        : Uint8Array.from([0xff, 0xd8, 0xff, marker, ...fake1x1])
      expect(() => sniffWindows(crafted)).toThrow(ImagePreviewError)
    }

    // Truncated SOI-only payload still fails cleanly.
    expect(() => sniffWindows(Uint8Array.of(0xff, 0xd8))).toThrow(ImagePreviewError)
  })

  it('caps the windows a JPEG header walk may read', () => {
    // Each maximum-size segment ends past its window, so it costs one read.
    const atLimit = jpegFile(Array<number>(IMAGE_HEADER_WINDOWS - 1).fill(JPEG_MAXIMUM_SEGMENT))
    const { header, windows } = sniffWindows(atLimit)
    expect(header).toEqual({ mimeType: 'image/jpeg', width: 1024, height: 768 })
    expect(windows).toHaveLength(IMAGE_HEADER_WINDOWS)
    const overLimit = jpegFile(Array<number>(IMAGE_HEADER_WINDOWS).fill(JPEG_MAXIMUM_SEGMENT))
    expect(() => sniffWindows(overLimit)).toThrow('JPEG metadata exceeds the preview limit')
    // Tiny segments cannot force a serial read of every window in the file.
    const tiny = jpegFile(Array<number>(((IMAGE_HEADER_WINDOWS + 1) * IMAGE_HEADER_BYTES) / 4).fill(2))
    expect(tiny.byteLength).toBeLessThan(IMAGE_FILE_BYTES)
    expect(() => sniffWindows(tiny)).toThrow('JPEG metadata exceeds the preview limit')
  })

  it('rejects an oversized JPEG before resuming its header walk', () => {
    const file = jpegFile([JPEG_MAXIMUM_SEGMENT])
    expect(() => sniffImageHeader(file.subarray(0, IMAGE_HEADER_BYTES), BigInt(IMAGE_FILE_BYTES + 1)))
      .toThrow('encoded size exceeds')
  })

  it('resumes a PNG chunk walk past metadata larger than the sniff', () => {
    const large = 3 * IMAGE_HEADER_BYTES
    const { header, windows } = sniffWindows(pngFile([large, 100]))
    expect(header).toEqual({ mimeType: 'image/png', width: 4000, height: 3000 })
    // Chunk payloads are skipped by length, never read.
    expect(windows).toEqual([0, 33 + 12 + large])
  })

  it('reads a PNG chunk header that straddles a sniff window boundary', () => {
    // IHDR ends at 33 and each chunk spends 12 bytes on length, type and CRC.
    for (let shift = 0; shift <= 8; shift += 1) {
      const { header } = sniffWindows(pngFile([IMAGE_HEADER_BYTES - 33 - 12 - 8 + shift]))
      expect(header).toEqual({ mimeType: 'image/png', width: 4000, height: 3000 })
    }
  })

  it('still rejects an APNG whose acTL follows large PNG metadata', () => {
    expect(() => sniffWindows(pngFile([2 * IMAGE_HEADER_BYTES], ['acTL'])))
      .toThrowError(new ImagePreviewError('Animated PNG preview is not supported'))
  })

  it('rejects PNG metadata that claims bytes beyond the file or ends early', () => {
    const file = pngFile([2 * IMAGE_HEADER_BYTES])
    expect(() => sniffWindows(file.subarray(0, IMAGE_HEADER_BYTES + 100)))
      .toThrow('PNG ended before image data')
    expect(() => sniffWindows(pngFile([2 * IMAGE_HEADER_BYTES], ['IEND'])))
      .toThrow('PNG ended before image data')
  })

  it('caps the windows a PNG chunk walk may read', () => {
    const atLimit = pngFile(Array<number>(IMAGE_HEADER_WINDOWS - 1).fill(IMAGE_HEADER_BYTES))
    const { header, windows } = sniffWindows(atLimit)
    expect(header).toEqual({ mimeType: 'image/png', width: 4000, height: 3000 })
    expect(windows).toHaveLength(IMAGE_HEADER_WINDOWS)
    const overLimit = pngFile(Array<number>(IMAGE_HEADER_WINDOWS).fill(IMAGE_HEADER_BYTES))
    expect(() => sniffWindows(overLimit)).toThrow('PNG metadata exceeds the preview limit')
  })
})


interface WebpTestChunk {
  readonly fourCC: string
  readonly body: Uint8Array
  readonly noPad?: boolean
}

function buildWebp(chunks: readonly WebpTestChunk[]): Uint8Array<ArrayBuffer> {
  let payloadLength = 4
  for (const chunk of chunks) {
    payloadLength += 8 + chunk.body.byteLength + (!chunk.noPad && (chunk.body.byteLength & 1) === 1 ? 1 : 0)
  }
  const out = new Uint8Array(8 + payloadLength)
  const view = new DataView(out.buffer)
  out.set([82, 73, 70, 70], 0)
  view.setUint32(4, payloadLength, true)
  out.set([87, 69, 66, 80], 8)
  let offset = 12
  for (const chunk of chunks) {
    for (let i = 0; i < 4; i += 1) out[offset + i] = chunk.fourCC.charCodeAt(i)
    view.setUint32(offset + 4, chunk.body.byteLength, true)
    out.set(chunk.body, offset + 8)
    offset += 8 + chunk.body.byteLength
    if (!chunk.noPad && (chunk.body.byteLength & 1) === 1) offset += 1
  }
  return out
}

function vp8xBody(width: number, height: number, flags = 0): Uint8Array<ArrayBuffer> {
  const body = new Uint8Array(10)
  body[0] = flags
  const w = width - 1
  const h = height - 1
  body[4] = w & 0xff
  body[5] = (w >>> 8) & 0xff
  body[6] = (w >>> 16) & 0xff
  body[7] = h & 0xff
  body[8] = (h >>> 8) & 0xff
  body[9] = (h >>> 16) & 0xff
  return body
}

function vp8Body(width: number, height: number, keyframe = true, extraLength = 0): Uint8Array<ArrayBuffer> {
  const body = new Uint8Array(10 + extraLength)
  const view = new DataView(body.buffer)
  if (!keyframe) body[0] = 0x01
  body.set([0x9d, 0x01, 0x2a], 3)
  view.setUint16(6, width & 0x3fff, true)
  view.setUint16(8, height & 0x3fff, true)
  return body
}

function vp8lBody(width: number, height: number, version = 0, extraLength = 0): Uint8Array<ArrayBuffer> {
  const body = new Uint8Array(5 + extraLength)
  const view = new DataView(body.buffer)
  body[0] = 0x2f
  const bits = ((width - 1) & 0x3fff) | (((height - 1) & 0x3fff) << 14) | ((version & 0x7) << 29)
  view.setUint32(1, bits >>> 0, true)
  return body
}

describe('WebP VP8X and bitstream validation', () => {
  it('rejects crafted VP8X dimension mismatch and sneaky ANIM/ANMF chunks', () => {
    // Crafted 48-byte VP8X(1x1, flags=0) + VP8(16383x16383) bypasses naive VP8X-only sniffing.
    const craftedBomb = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(1, 1, 0) },
      { fourCC: 'VP8 ', body: vp8Body(16_383, 16_383, true) },
    ])
    expect(craftedBomb.byteLength).toBe(48)
    expect(() => sniffWindows(craftedBomb)).toThrow(ImagePreviewError)

    // Mismatched VP8X vs VP8L dimensions must also be rejected.
    const mismatchLossless = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
      { fourCC: 'VP8L', body: vp8lBody(128, 128) },
    ])
    expect(() => sniffWindows(mismatchLossless)).toThrow(ImagePreviewError)

    // ANIM or ANMF with cleared VP8X anim bit must still be rejected unconditionally.
    for (const animChunk of ['ANIM', 'ANMF'] as const) {
      const sneakyAnim = buildWebp([
        { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
        { fourCC: animChunk, body: new Uint8Array(24) },
        { fourCC: 'VP8 ', body: vp8Body(64, 64, true) },
      ])
      expect(() => sniffWindows(sneakyAnim))
        .toThrowError(new ImagePreviewError('Animated WebP preview is not supported'))
    }
  })

  it('rejects non-keyframe VP8, unsupported VP8L versions, VP8X-only files, and invalid initial chunks', () => {
    const nonKeyframe = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
      { fourCC: 'VP8 ', body: vp8Body(64, 64, false) },
    ])
    expect(() => sniffWindows(nonKeyframe)).toThrow(ImagePreviewError)

    const simpleNonKeyframe = buildWebp([
      { fourCC: 'VP8 ', body: vp8Body(64, 64, false) },
    ])
    expect(() => sniffWindows(simpleNonKeyframe)).toThrow(ImagePreviewError)

    const badVp8lVersion = buildWebp([
      { fourCC: 'VP8L', body: vp8lBody(64, 64, 1) },
    ])
    expect(() => sniffWindows(badVp8lVersion)).toThrow(ImagePreviewError)

    const vp8xOnly = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
    ])
    expect(() => sniffWindows(vp8xOnly)).toThrow(ImagePreviewError)

    const unexpectedInitial = buildWebp([
      { fourCC: 'JUNK', body: new Uint8Array(8) },
      { fourCC: 'VP8 ', body: vp8Body(64, 64, true) },
    ])
    expect(() => sniffWindows(unexpectedInitial)).toThrow(ImagePreviewError)

    const duplicateVp8x = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
      { fourCC: 'VP8 ', body: vp8Body(64, 64, true) },
    ])
    expect(() => sniffWindows(duplicateVp8x)).toThrow(ImagePreviewError)
  })

  it('accepts valid minimal VP8L files shorter than 30 bytes', () => {
    // 12B RIFF + 8B VP8L header + 5B bitstream header + 1B payload = 26 bytes.
    const tiny = buildWebp([
      { fourCC: 'VP8L', body: vp8lBody(1, 1, 0, 1) },
    ])
    expect(tiny.byteLength).toBe(26)
    expect(sniffWindows(tiny).header).toEqual({ mimeType: 'image/webp', width: 1, height: 1 })

    // Odd-length final bitstream omitting its trailing RIFF pad byte is accepted.
    const unpaddedOdd = buildWebp([
      { fourCC: 'VP8L', body: vp8lBody(16, 12, 0, 2), noPad: true },
    ])
    expect(unpaddedOdd.byteLength).toBe(27)
    expect(sniffWindows(unpaddedOdd).header).toEqual({ mimeType: 'image/webp', width: 16, height: 12 })
  })

  it('resumes a WebP chunk walk past metadata/ALPH larger than the sniff window', () => {
    const extended = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(1000, 800, 0x10) },
      { fourCC: 'ICCP', body: new Uint8Array(4 * 1024) },
      { fourCC: 'ALPH', body: new Uint8Array(128 * 1024) },
      { fourCC: 'VP8 ', body: vp8Body(1000, 800, true, 32) },
    ])
    const { header, windows } = sniffWindows(extended)
    expect(header).toEqual({ mimeType: 'image/webp', width: 1000, height: 800 })
    // ICCP and ALPH payloads are skipped by length in a single jump.
    expect(windows).toEqual([0, 12 + 18 + (8 + 4 * 1024) + (8 + 128 * 1024)])

    // A bitstream chunk header straddling a sniff window boundary is reread whole.
    for (let shift = 0; shift <= 18; shift += 1) {
      const alen = IMAGE_HEADER_BYTES - (12 + 18 + 8) - 18 + shift
      const straddled = buildWebp([
        { fourCC: 'VP8X', body: vp8xBody(320, 240, 0x10) },
        { fourCC: 'ALPH', body: new Uint8Array(alen) },
        { fourCC: 'VP8 ', body: vp8Body(320, 240, true) },
      ])
      expect(sniffWindows(straddled).header).toEqual({ mimeType: 'image/webp', width: 320, height: 240 })
    }
  })

  it('caps the windows a WebP chunk walk may read and rejects oversized VP8X before continuing', () => {
    const side = Math.floor(Math.sqrt(IMAGE_DECODED_BYTES / 4)) + 1
    const oversizedCanvas = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(side, side, 0x10) },
      { fourCC: 'ALPH', body: new Uint8Array(2 * IMAGE_HEADER_BYTES) },
      { fourCC: 'VP8 ', body: vp8Body(side, side, true) },
    ])
    expect(() => sniffImageHeader(oversizedCanvas.subarray(0, IMAGE_HEADER_BYTES), BigInt(oversizedCanvas.byteLength)))
      .toThrow('decoded-memory limit')

    const makeManyChunks = (count: number) => buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0) },
      ...Array.from({ length: count }, () => ({ fourCC: 'JUNK', body: new Uint8Array(IMAGE_HEADER_BYTES) })),
      { fourCC: 'VP8 ', body: vp8Body(64, 64, true) },
    ])
    const atLimit = makeManyChunks(IMAGE_HEADER_WINDOWS - 1)
    const { header, windows } = sniffWindows(atLimit)
    expect(header).toEqual({ mimeType: 'image/webp', width: 64, height: 64 })
    expect(windows).toHaveLength(IMAGE_HEADER_WINDOWS)

    const overLimit = makeManyChunks(IMAGE_HEADER_WINDOWS)
    expect(() => sniffWindows(overLimit)).toThrow('WebP metadata exceeds the preview limit')
  })
})
