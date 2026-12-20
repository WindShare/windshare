interface WebpTestChunk {
  readonly fourCC: string
  readonly body: Uint8Array
  readonly noPad?: boolean
}

export function buildWebp(chunks: readonly WebpTestChunk[]): Uint8Array<ArrayBuffer> {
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

export function vp8xBody(width: number, height: number, flags = 0): Uint8Array<ArrayBuffer> {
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

export function vp8Header(width: number, height: number, keyframe = true, extraLength = 0): Uint8Array<ArrayBuffer> {
  const body = new Uint8Array(10 + extraLength)
  const view = new DataView(body.buffer)
  if (!keyframe) body[0] = 0x01
  body.set([0x9d, 0x01, 0x2a], 3)
  view.setUint16(6, width & 0x3fff, true)
  view.setUint16(8, height & 0x3fff, true)
  return body
}

export function vp8lHeader(width: number, height: number, version = 0, extraLength = 0): Uint8Array<ArrayBuffer> {
  const body = new Uint8Array(5 + extraLength)
  const view = new DataView(body.buffer)
  body[0] = 0x2f
  const bits = ((width - 1) & 0x3fff) | (((height - 1) & 0x3fff) << 14) | ((version & 0x7) << 29)
  view.setUint32(1, bits >>> 0, true)
  return body
}

// Chromium's canvas encoder, 512 x 256 solid black at quality 0.15. An
// uncompressed alpha plane keeps the frame beyond two 64 KiB sniff windows
// without a large binary fixture or dependence on browser WebP encoders.
const BLACK_VP8 = Buffer.from(
  'sB4AnQEqAAIAAT9VqtFiMayqJiAIAjAqiWlu4XdhG0AJ7APfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32yc' +
  'h77ZOQ99snIe+2TkPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32y' +
  'ch77ZOQ99snIe+2TkPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32' +
  'ych77ZOQ99snIe+2TkPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D3pAA/v+vzQAAAAAAAAAAAAAAAAAAAA==',
  'base64',
)

export function transparentWebp(): Uint8Array<ArrayBuffer> {
  const width = 512
  const height = 256
  const alpha = new Uint8Array(1 + width * height)
  alpha.fill(128, 1)
  return buildWebp([
    { fourCC: 'VP8X', body: vp8xBody(width, height, 0x10) },
    { fourCC: 'ALPH', body: alpha },
    { fourCC: 'VP8 ', body: BLACK_VP8 },
  ])
}
