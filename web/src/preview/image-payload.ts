import { AUTOMATIC_PHOTO_ENCODED_BYTES } from './automatic-photo'
import {
  IMAGE_HEADER_BYTES,
  continueImageHeader,
  isImageHeaderContinuation,
  sniffImageHeader,
  type ImageHeaderContinuation,
} from './image-header'
import { ImagePreviewError, type ImageHeader } from './image-policy'

type ImageReadPlan =
  | { readonly kind: 'payload'; readonly header: ImageHeader }
  | { readonly kind: 'window'; readonly continuation: ImageHeaderContinuation; readonly header: ImageHeader | undefined }

export function planImageRead(probe: ImageHeader | ImageHeaderContinuation, exactSize: bigint): ImageReadPlan {
  if (!isImageHeaderContinuation(probe)) return { kind: 'payload', header: probe }

  // VP8X fixes the budget before ALPH or ICCP. Within the automatic transfer
  // allowance, a separate bitstream read would serialize otherwise parallel
  // blocks. Larger manual previews still reject bad headers before a full read.
  if (probe.format === 'webp' && exactSize <= BigInt(AUTOMATIC_PHOTO_ENCODED_BYTES)) {
    return { kind: 'payload', header: probe.header }
  }
  return { kind: 'window', continuation: probe, header: 'header' in probe ? probe.header : undefined }
}

export function verifiedImageBlob(bytes: Uint8Array<ArrayBuffer>, header: ImageHeader): Blob {
  if (header.mimeType === 'image/webp') verifyWebpPayload(bytes, header)
  return new Blob([bytes], { type: header.mimeType })
}

function verifyWebpPayload(bytes: Uint8Array, expected: ImageHeader): void {
  // Check the very bytes handed to the decoder, including when earlier ranges
  // came from a different cache entry. Subarrays preserve the same walk limits
  // without copying metadata or scheduling more network reads.
  const size = BigInt(bytes.byteLength)
  let probe = sniffImageHeader(bytes.subarray(0, IMAGE_HEADER_BYTES), size)
  while (isImageHeaderContinuation(probe) && probe.format === 'webp') {
    const window = bytes.subarray(probe.offset, probe.offset + IMAGE_HEADER_BYTES)
    probe = continueImageHeader(window, probe, size)
  }
  if (probe === undefined || isImageHeaderContinuation(probe) || probe.mimeType !== expected.mimeType ||
      probe.width !== expected.width || probe.height !== expected.height) {
    throw new ImagePreviewError('WebP payload disagrees with its preview header')
  }
}
