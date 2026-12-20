import { MAXIMUM_CHUNK_BYTES } from '../catalog/records'
import { BLOCK_BROKER_PARALLEL_READS } from '../content/broker'
import { byteRange, type FileGeometry } from '../content/geometry'
import { isImageHeaderContinuation, type ImageHeaderContinuation } from './image-header'
import { IMAGE_HEADER_BYTES, type ImageHeader } from './image-policy'
import { verifyWebpPayload } from './webp-header'

type ImageReadPlan =
  | { readonly kind: 'payload'; readonly expected: ImageHeader }
  | { readonly kind: 'window'; readonly continuation: ImageHeaderContinuation; readonly expected: ImageHeader | undefined }

export function planImageRead(probe: ImageHeader | ImageHeaderContinuation, geometry: FileGeometry): ImageReadPlan {
  if (!isImageHeaderContinuation(probe)) return { kind: 'payload', expected: probe }

  if (probe.format === 'webp') {
    // VP8X already bounds the canvas. Waiting for a separate frame probe can
    // serialize a whole parallel window behind a small final block.
    if (shouldReadWebpPayload(geometry)) return { kind: 'payload', expected: probe.canvas }
    return { kind: 'window', continuation: probe, expected: probe.canvas }
  }
  return { kind: 'window', continuation: probe, expected: probe.format === 'png' ? probe.header : undefined }
}

function shouldReadWebpPayload(geometry: FileGeometry): boolean {
  // Even with tiny sender blocks, avoid a speculative round trip for a file
  // costing at most one maximum-sized block. Larger reads use actual geometry.
  if (geometry.exactSize <= BigInt(MAXIMUM_CHUNK_BYTES)) return true
  const initial = geometry.blocksCovering(byteRange(0n, BigInt(IMAGE_HEADER_BYTES)))
  return geometry.blockCount - initial.end <= BigInt(BLOCK_BROKER_PARALLEL_READS)
}

export function createPreviewBlob(bytes: Uint8Array<ArrayBuffer>, expected: ImageHeader): Blob {
  if (expected.mimeType === 'image/webp') verifyWebpPayload(bytes, expected)
  return new Blob([bytes], { type: expected.mimeType })
}
