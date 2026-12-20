export const IMAGE_FILE_BYTES = 64 * 1024 * 1024
export const IMAGE_MAXIMUM_DIMENSION = 16_384
export const IMAGE_DECODED_BYTES = 128 * 1024 * 1024
export const IMAGE_HEADER_BYTES = 64 * 1024
// Bounds serial metadata reads across image formats (at most 4 MiB)
// that a file of many tiny segments could force. Real metadata needs far
// fewer: a Google Cardboard photo carrying its right-eye image and audio in
// XMP puts the JPEG frame header 2.8 MiB in, 24 windows deep.
export const IMAGE_HEADER_WINDOWS = 64

export interface HeaderWindow {
  readonly offset: number
  /** Sniff windows already walked, including the initial header window. */
  readonly windows: number
}

export interface ImageHeader {
  readonly mimeType: 'image/png' | 'image/jpeg' | 'image/webp'
  readonly width: number
  readonly height: number
}

export class ImagePreviewError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'ImagePreviewError'
  }
}

export function requirePreviewFileSize(exactSize: bigint): void {
  if (exactSize <= 0n || exactSize > BigInt(IMAGE_FILE_BYTES)) {
    throw new ImagePreviewError('Image encoded size exceeds the preview limit')
  }
}

export function validateDimensions<Header extends ImageHeader>(header: Header, exactSize: bigint): Header {
  requirePreviewFileSize(exactSize)
  if (
    !Number.isSafeInteger(header.width) || !Number.isSafeInteger(header.height) ||
    header.width <= 0 || header.height <= 0 ||
    header.width > IMAGE_MAXIMUM_DIMENSION || header.height > IMAGE_MAXIMUM_DIMENSION ||
    BigInt(header.width) * BigInt(header.height) * 4n > BigInt(IMAGE_DECODED_BYTES)
  ) {
    throw new ImagePreviewError('Image dimensions exceed the decoded-memory limit')
  }
  return Object.freeze(header)
}
