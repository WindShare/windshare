import { readFileSync } from 'node:fs'

import { describe, expect, it, vi } from 'vitest'

import type { CatalogEntry } from '../../src/catalog/records'
import { ConnectivityRouteAuthority } from '../../src/connectivity/receiver-policy'
import { byteRange, FileGeometry, type ByteRange } from '../../src/content/geometry'
import {
  BLOCK_BROKER_PARALLEL_READS,
  BlockBroker,
  LaneSet,
  type BlockDemand,
  type BlockLane,
  type BlockRangeReader,
} from '../../src/content/broker'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import type { RevisionReader } from '../../src/content/session-services'
import { AutomaticPhotoDeferredError } from '../../src/preview/automatic-photo'
import { IMAGE_HEADER_BYTES, ImagePreviewError } from '../../src/preview/image-policy'
import { buildWebp, transparentWebp, vp8Header, vp8lHeader, vp8xBody } from './webp-fixtures'
import { VideoPreviewError, type Mp4Segment, type PreviewRangeSource } from '../../src/preview/mp4-range'
import { FaultScope, SourceFaultCode, TransferFaultError, sourceFault } from '../../src/transfer/fault'
import {
  FilePreview,
  isPositionLocalPreviewFailure,
  PreviewRevisionChangedError,
  PreviewRuntimeError,
  type PreviewPorts,
  type VideoRangePort,
} from '../../src/preview/preview'

// Lets a test break the image header walk's progress invariant.
const headerWalk = vi.hoisted(() => ({ stall: false }))
vi.mock('../../src/preview/image-header', async (importOriginal) => {
  const original = await importOriginal<typeof import('../../src/preview/image-header')>()
  return {
    ...original,
    continueImageHeader: (...args: Parameters<typeof original.continueImageHeader>) =>
      headerWalk.stall ? args[1] : original.continueImageHeader(...args),
  }
})

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

function fileEntry(size: bigint, name = 'preview.bin'): Extract<CatalogEntry, { kind: 'file' }> {
  return Object.freeze({ kind: 'file', id: identity(2), idText: 'file', name, expectedSize: size })
}

class ByteLane implements BlockLane {
  readonly id = 1
  readonly calls: bigint[] = []
  readonly #bytes: Uint8Array<ArrayBuffer>

  constructor(bytes: Uint8Array<ArrayBuffer>) {
    this.#bytes = bytes
  }

  async fetchBlock(demand: BlockDemand, signal: AbortSignal): Promise<BlockRecord> {
    signal.throwIfAborted()
    this.calls.push(demand.localBlockIndex)
    const range = demand.descriptor.geometry.blockPlaintext(demand.localBlockIndex)
    return Object.freeze({
      descriptor: demand.descriptor,
      localBlockIndex: demand.localBlockIndex,
      data: this.#bytes.slice(Number(range.start), Number(range.end)),
    })
  }
}

function runtime(bytes: Uint8Array<ArrayBuffer>, blockSize: bigint) {
  const descriptor: FileRevisionDescriptor = Object.freeze({
    shareInstance: identity(1),
    shareInstanceId: 'share',
    fileId: identity(2),
    fileIdText: 'file',
    fileRevision: identity(3),
    fileRevisionText: 'revision',
    exactSize: BigInt(bytes.byteLength),
    geometry: new FileGeometry(BigInt(bytes.byteLength), blockSize),
  })
  const lane = new ByteLane(bytes)
  const lanes = new LaneSet()
  lanes.add(lane, 'application-relay')
  const upstreamBroker = new BlockBroker(lanes)
  const routes = new ConnectivityRouteAuthority()
  const broker: BlockRangeReader = Object.freeze({
    readRange: (
      revision: FileRevisionDescriptor,
      leaseId: Uint8Array,
      range: ByteRange,
      options: NonNullable<Parameters<BlockRangeReader['readRange']>[3]> = {},
    ) => upstreamBroker.readRouteAuthorizedRange(
      revision,
      leaseId,
      range,
      { ...options, routes },
    ),
  })
  let releases = 0
  const revisions = {
    open: async () => ({
      descriptor,
      leaseId: identity(4),
      release: async () => { releases += 1 },
    }),
  } satisfies RevisionReader
  return { broker, descriptor, lane, releases: () => releases, revisions }
}

function animatedWebp(): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(30)
  bytes.set([82, 73, 70, 70])
  new DataView(bytes.buffer).setUint32(4, 22, true)
  bytes.set([87, 69, 66, 80, 86, 80, 56, 88], 8)
  new DataView(bytes.buffer).setUint32(16, 10, true)
  bytes[20] = 0x02
  return bytes
}

function animatedPng(): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(53)
  bytes.set([137, 80, 78, 71, 13, 10, 26, 10])
  const view = new DataView(bytes.buffer)
  view.setUint32(8, 13, false)
  bytes.set([73, 72, 68, 82], 12)
  view.setUint32(16, 64, false)
  view.setUint32(20, 48, false)
  view.setUint32(33, 0, false)
  bytes.set([97, 99, 84, 76], 37)
  view.setUint32(45, 1_000_000, false)
  bytes.set([73, 68, 65, 84], 49)
  return bytes
}

function truncatedJpeg(): Uint8Array<ArrayBuffer> {
  // SOI + one EXIF segment and EOI: no frame header for the sniff to find.
  const bytes = new Uint8Array(2 + 2 + 16 + 2)
  bytes.set([0xff, 0xd8, 0xff, 0xe1, 0x00, 0x10], 0)
  bytes.set([0xff, 0xd9], bytes.byteLength - 2)
  return bytes
}

function pngFile(size: number, width: number, height: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(size)
  bytes.set([137, 80, 78, 71, 13, 10, 26, 10])
  new DataView(bytes.buffer).setUint32(8, 13, false)
  bytes.set([73, 72, 68, 82], 12)
  new DataView(bytes.buffer).setUint32(16, width, false)
  new DataView(bytes.buffer).setUint32(20, height, false)
  new DataView(bytes.buffer).setUint32(33, size - 41, false)
  bytes.set([73, 68, 65, 84], 37)
  return bytes
}

function pngWithMetadata(width: number, height: number): Uint8Array<ArrayBuffer> {
  // C2PA manifests can push IDAT beyond the first sniff window.
  const metadata = 150 * 1024
  const bytes = new Uint8Array(33 + 12 + metadata + 12 + 1024)
  const view = new DataView(bytes.buffer)
  bytes.set(pngFile(41, width, height).subarray(0, 33))
  view.setUint32(33, metadata, false)
  bytes.set([99, 97, 66, 88], 37)
  view.setUint32(33 + 12 + metadata, 1024, false)
  bytes.set([73, 68, 65, 84], 33 + 12 + metadata + 4)
  return bytes
}

// Camera EXIF previews and MPF segments put the frame header past one sniff.
function cameraJpegFile(metadataSegments: number, width: number, height: number): Uint8Array<ArrayBuffer> {
  const segment = 2 + 0xffff
  const frame = 2 + metadataSegments * segment
  const bytes = new Uint8Array(frame + 2 + 17 + 2)
  const view = new DataView(bytes.buffer)
  bytes.set([0xff, 0xd8])
  for (let index = 0; index < metadataSegments; index += 1) {
    bytes.set([0xff, 0xe1, 0xff, 0xff], 2 + index * segment)
  }
  bytes.set([0xff, 0xc0], frame)
  view.setUint16(frame + 2, 17, false)
  view.setUint16(frame + 5, height, false)
  view.setUint16(frame + 7, width, false)
  bytes.set([0xff, 0xda], frame + 19)
  return bytes
}

function mp4ShapedFile(size: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(size)
  new DataView(bytes.buffer).setUint32(0, 24, false)
  bytes.set([102, 116, 121, 112], 4)
  return bytes
}

function ftypFile(major: string, compatible: readonly string[] = [], size = 64): Uint8Array<ArrayBuffer> {
  const boxSize = 16 + compatible.length * 4
  const bytes = new Uint8Array(Math.max(size, boxSize))
  new DataView(bytes.buffer).setUint32(0, boxSize, false)
  bytes.set([102, 116, 121, 112], 4)
  bytes.set([...major.padEnd(4, ' ')].slice(0, 4).map((c) => c.charCodeAt(0)), 8)
  // bytes 12..15 remain minor_version 0.
  compatible.forEach((brand, index) => {
    bytes.set([...brand.padEnd(4, ' ')].slice(0, 4).map((c) => c.charCodeAt(0)), 16 + index * 4)
  })
  return bytes
}

function urlPorts(extra: PreviewPorts = {}) {
  const created: Blob[] = []
  const revoked: string[] = []
  let next = 1
  const ports: PreviewPorts = {
    ...extra,
    createObjectUrl: (blob) => {
      created.push(blob)
      return `blob:preview-${next++}`
    },
    revokeObjectUrl: (url) => revoked.push(url),
  }
  return { created, ports, revoked }
}

describe('v2 file preview runtime', () => {
  it('rejects oversized automatic candidates before opening a revision', async () => {
    const fixture = runtime(new Uint8Array(1), 1n)
    const revisions = { open: vi.fn(fixture.revisions.open) }
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(4n * 1024n * 1024n + 1n, 'large.png'),
      revisions, fixture.broker, new AbortController().signal,
    )).rejects.toThrow('Use Preview')
    expect(revisions.open).not.toHaveBeenCalled()
    expect(fixture.lane.calls).toEqual([])
  })

  it('checks automatic decoded size before a full read, then reuses the header for manual preview', async () => {
    const bytes = pngFile(100 * 1024, 4000, 3000)
    const fixture = runtime(bytes, 32n * 1024n)
    const decodeImage = vi.fn(async () => ({ width: 4000, height: 3000 }))
    const urls = urlPorts({ decodeImage })
    const entry = fileEntry(BigInt(bytes.byteLength), 'portrait.png')
    await expect(FilePreview.openAutomaticPhoto(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )).rejects.toThrow('larger image')
    expect(fixture.lane.calls).toEqual([0n, 1n])
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
    const manual = await FilePreview.open(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )
    expect(manual.current.kind).toBe('image')
    expect(fixture.lane.calls).toEqual([0n, 1n, 2n, 3n])
    await manual.close()
  })

  it.each([
    ['animated.webp', animatedWebp()],
    ['animated.png', animatedPng()],
    ['truncated.jpg', truncatedJpeg()],
  ] as const)('defers automatic photos that fail image-format inspection (%s)', async (name, bytes) => {
    const fixture = runtime(bytes, BigInt(bytes.byteLength))
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(BigInt(bytes.byteLength), name),
      fixture.revisions, fixture.broker, new AbortController().signal,
    )).rejects.toMatchObject({ name: 'AutomaticPhotoDeferredError', cause: expect.any(ImagePreviewError) })
    expect(fixture.releases()).toBe(1)
    // Manual Preview still surfaces the format failure so the user can act on it.
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), name),
      fixture.revisions, fixture.broker, new AbortController().signal,
    )).rejects.toThrow(/Animated|ended before its frame header/i)
    expect(fixture.releases()).toBe(2)
  })

  it('releases the revision and throws PreviewRevisionChangedError when revision size disagrees with catalog metadata', async () => {
    const bytes = pngFile(128, 20, 10)
    const fixture = runtime(bytes, 64n)
    const staleEntry = fileEntry(BigInt(bytes.byteLength + 16), 'edited.png')

    const error = await FilePreview.open(
      staleEntry, fixture.revisions, fixture.broker, new AbortController().signal,
    ).catch((caught: unknown) => caught)

    expect(error).toBeInstanceOf(PreviewRevisionChangedError)
    expect(error).not.toBeInstanceOf(PreviewRuntimeError)
    expect(isPositionLocalPreviewFailure(error)).toBe(false)
    expect(fixture.releases()).toBe(1)
  })

  it('retains browser decode evidence when automatic presentation is deferred', async () => {
    const fixture = runtime(pngFile(128, 20, 10), 64n)
    const failure = new DOMException('The image data is invalid', 'InvalidStateError')
    const urls = urlPorts({ decodeImage: async () => { throw failure } })
    const entry = fileEntry(128n, 'photo.png')
    await expect(FilePreview.openAutomaticPhoto(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )).rejects.toMatchObject({
      name: 'AutomaticPhotoDeferredError',
      cause: { name: 'ImagePreviewError', cause: failure },
    })
    await expect(FilePreview.open(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )).rejects.toMatchObject({ name: 'ImagePreviewError', cause: failure })
    expect(fixture.releases()).toBe(2)
    expect(urls.created).toEqual([])
  })

  it.each([new Error('range read failed'), new PreviewRuntimeError('invalid content range')])(
    'preserves source failures during automatic presentation: %s', async (failure) => {
      const fixture = runtime(pngFile(128, 20, 10), 64n)
      const broker: BlockRangeReader = {
        readRange: async function* () { yield await Promise.reject(failure) },
      }
      await expect(FilePreview.openAutomaticPhoto(
        fileEntry(128n, 'photo.png'), fixture.revisions, broker, new AbortController().signal,
      )).rejects.toBe(failure)
      expect(fixture.releases()).toBe(1)
    },
  )

  it('never promotes an image extension to automatic MP4 decoding', async () => {
    const bytes = mp4ShapedFile(100 * 1024)
    const fixture = runtime(bytes, 64n * 1024n)
    const openVideo = vi.fn()
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(BigInt(bytes.byteLength), 'disguised.png'),
      fixture.revisions, fixture.broker, new AbortController().signal, { openVideo },
    )).rejects.toThrow('Use Preview')
    expect(openVideo).not.toHaveBeenCalled()
    expect(fixture.lane.calls).toEqual([0n])
    expect(fixture.releases()).toBe(1)
  })

  it('aborts speculative decoding without publishing or leaking an object URL', async () => {
    const bytes = pngFile(128, 20, 10)
    const fixture = runtime(bytes, 64n)
    const controller = new AbortController()
    const urls = urlPorts({ decodeImage: async () => {
      controller.abort(new DOMException('Download admitted', 'AbortError'))
      return { width: 20, height: 10 }
    } })
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(128n, 'photo.png'), fixture.revisions, fixture.broker, controller.signal, urls.ports,
    )).rejects.toMatchObject({ name: 'AbortError' })
    expect(urls.created).toEqual([])
    expect(fixture.releases()).toBe(1)
  })

  it('sniffs before decode, reuses cached header blocks, and revokes its image URL', async () => {
    const bytes = pngFile(70 * 1024, 320, 200)
    const fixture = runtime(bytes, 32n * 1024n)
    const urls = urlPorts({
      decodeImage: async (blob, signal) => {
        signal.throwIfAborted()
        expect(blob.size).toBe(bytes.byteLength)
        return { width: 320, height: 200 }
      },
    })
    const preview = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'still.png'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )

    expect(preview.current).toMatchObject({
      kind: 'image',
      mimeType: 'image/png',
      url: 'blob:preview-1',
      width: 320,
      height: 200,
    })
    expect(preview.imageBlob).toBeDefined()
    expect(preview.imageBlob?.size).toBe(bytes.byteLength)
    expect(new Uint8Array(await preview.imageBlob!.arrayBuffer())).toEqual(bytes)
    expect(fixture.lane.calls).toEqual([0n, 1n, 2n])
    expect(fixture.releases()).toBe(1)
    await preview.close()
    expect(preview.imageBlob).toBeUndefined()
    expect(urls.revoked).toEqual(['blob:preview-1'])
    expect(fixture.releases()).toBe(1)
  })

  it('previews a camera JPEG whose metadata pushes the frame header past the sniff', async () => {
    const bytes = cameraJpegFile(3, 6000, 4000)
    const fixture = runtime(bytes, 64n * 1024n)
    const urls = urlPorts({ decodeImage: async () => ({ width: 6000, height: 4000 }) })
    const preview = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'DSC_0001.JPG'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )
    expect(preview.current).toMatchObject({ kind: 'image', mimeType: 'image/jpeg', width: 6000, height: 4000 })
    // Each resumed header window is cached and reused by the full read.
    expect(fixture.lane.calls).toEqual([0n, 1n, 2n, 3n])
    await preview.close()
  })

  it('defers oversized automatic PNGs before metadata reads while preserving manual preview', async () => {
    const bytes = pngWithMetadata(4000, 3000)
    const fixture = runtime(bytes, 64n * 1024n)
    const decodeImage = vi.fn(async () => ({ width: 4000, height: 3000 }))
    const urls = urlPorts({ decodeImage })
    const entry = fileEntry(BigInt(bytes.byteLength), 'large.png')
    await expect(FilePreview.openAutomaticPhoto(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )).rejects.toBeInstanceOf(AutomaticPhotoDeferredError)
    expect(fixture.lane.calls).toEqual([0n])
    expect(decodeImage).not.toHaveBeenCalled()
    expect(urls.created).toEqual([])
    expect(fixture.releases()).toBe(1)

    const manual = await FilePreview.open(
      entry, fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    )
    expect(manual.current).toMatchObject({ kind: 'image', width: 4000, height: 3000 })
    expect(new Set(fixture.lane.calls)).toEqual(new Set([0n, 1n, 2n]))
    expect(fixture.lane.calls).toHaveLength(3)
    await manual.close()
    expect(fixture.releases()).toBe(2)
  })

  it.each(['open', 'openAutomaticPhoto'] as const)('%s previews a PNG with large metadata', async (operation) => {
    const bytes = pngWithMetadata(1024, 1024)
    const fixture = runtime(bytes, 64n * 1024n)
    const urls = urlPorts({ decodeImage: async () => ({ width: 1024, height: 1024 }) })
    const preview = await FilePreview[operation](
      fileEntry(BigInt(bytes.byteLength), 'generated.png'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )
    expect(preview.current).toMatchObject({ kind: 'image', mimeType: 'image/png', width: 1024, height: 1024 })
    await preview.close()
  })

  it('fails an image header walk that stops advancing instead of looping', async () => {
    const bytes = cameraJpegFile(3, 6000, 4000)
    const fixture = runtime(bytes, 64n * 1024n)
    headerWalk.stall = true
    try {
      await expect(FilePreview.open(
        fileEntry(BigInt(bytes.byteLength), 'DSC_0001.JPG'),
        fixture.revisions,
        fixture.broker,
        new AbortController().signal,
        urlPorts().ports,
      )).rejects.toThrow('Image header walk did not advance')
    } finally {
      headerWalk.stall = false
    }
    // The stalled continuation is rejected before its window is read again.
    expect(fixture.lane.calls).toEqual([0n, 1n, 2n])
    expect(fixture.releases()).toBe(1)
  })

  it('cancels a superseded video seek without releasing the preview lease', async () => {
    const bytes = mp4ShapedFile(1 << 20)
    const fixture = runtime(bytes, 64n * 1024n)
    const pending: AbortSignal[] = []
    const openVideo = async (source: PreviewRangeSource): Promise<VideoRangePort> => {
      await source.read(byteRange(0n, 16n), new AbortController().signal)
      await source.read(byteRange(source.exactSize - 16n, source.exactSize), new AbortController().signal)
      return {
        metadata: {
          durationSeconds: 10,
          width: 640,
          height: 360,
          codec: 'avc1.42001e',
          mimeType: 'video/mp4; codecs="avc1.42001e"',
        },
        segmentAt: async (seconds, signal): Promise<Mp4Segment> => {
          if (seconds === 1) {
            pending.push(signal)
            return await new Promise((_resolve, reject) => {
              const abort = () => reject(signal.reason)
              signal.addEventListener('abort', abort, { once: true })
              if (signal.aborted) abort()
            })
          }
          const start = seconds === 0 ? 100_000n : 200_000n
          const sample = await source.read(byteRange(start, start + 4n), signal)
          return Object.freeze({
            bytes: new Blob([sample], { type: 'video/mp4' }),
            keyframeSeconds: seconds,
            decodeSeconds: seconds + 0.2,
          })
        },
      }
    }
    const urls = urlPorts({ openVideo, supportsVideo: () => true })
    const preview = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'clip.mp4'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )
    expect(preview.current).toMatchObject({ kind: 'video', url: 'blob:preview-1', keyframeSeconds: 0, decodeSeconds: 0.2 })
    expect(fixture.releases()).toBe(0)

    const superseded = preview.seek(1)
    await Promise.resolve()
    const latest = preview.seek(2)
    await expect(superseded).rejects.toMatchObject({ name: 'AbortError' })
    await expect(latest).resolves.toMatchObject({ url: 'blob:preview-2', keyframeSeconds: 2, decodeSeconds: 2.2 })
    expect(pending[0]?.aborted).toBe(true)
    expect(urls.revoked).toEqual(['blob:preview-1'])
    expect(fixture.releases()).toBe(0)
    expect(new Set(fixture.lane.calls).size).toBeLessThanOrEqual(4)

    await preview.close()
    expect(urls.revoked).toEqual(['blob:preview-1', 'blob:preview-2'])
    expect(fixture.releases()).toBe(1)
  })

  it('rejects a browser decode whose dimensions disagree with the bounded header', async () => {
    const bytes = pngFile(128, 20, 10)
    const fixture = runtime(bytes, 64n)
    const urls = urlPorts({ decodeImage: async () => ({ width: 21, height: 10 }) })
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'forged.png'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )).rejects.toThrow('dimensions disagree')
    expect(urls.created).toHaveLength(0)
    expect(fixture.releases()).toBe(1)
  })

  it('presents the oriented dimensions when the browser applies a quarter-turn orientation', async () => {
    const bytes = pngFile(128, 20, 10)
    const fixture = runtime(bytes, 64n)
    const urls = urlPorts({ decodeImage: async () => ({ width: 10, height: 20 }) })
    const preview = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'portrait.png'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )
    expect(preview.current).toMatchObject({ kind: 'image', width: 10, height: 20 })
    await preview.close()
  })

  it('rejects an MP4 codec the browser cannot decode before reading a sample', async () => {
    const bytes = mp4ShapedFile(128)
    const fixture = runtime(bytes, 64n)
    let sampleReads = 0
    const urls = urlPorts({
      openVideo: async () => ({
        metadata: {
          durationSeconds: 1,
          width: 20,
          height: 10,
          codec: 'avc1.42001e',
          mimeType: 'video/mp4; codecs="avc1.42001e"',
        },
        segmentAt: async () => {
          sampleReads += 1
          return { bytes: new Blob(), keyframeSeconds: 0, decodeSeconds: 0 }
        },
      }),
      supportsVideo: () => false,
    })
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'unsupported.mp4'),
      fixture.revisions,
      fixture.broker,
      new AbortController().signal,
      urls.ports,
    )).rejects.toThrow('does not support')
    expect(sampleReads).toBe(0)
    expect(fixture.releases()).toBe(1)
  })
})

describe('position-local preview failure classification', () => {
  it('treats only a bounded MP4 parser rejection as local to the requested position', () => {
    expect(isPositionLocalPreviewFailure(new VideoPreviewError('MP4 sample geometry exceeds the preview limits'))).toBe(true)
    expect(isPositionLocalPreviewFailure(new PreviewRuntimeError('preview integrity failed'))).toBe(false)
    expect(isPositionLocalPreviewFailure(new TransferFaultError(
      sourceFault(FaultScope.FileLocal, SourceFaultCode.RevisionChanged),
      'revision changed',
    ))).toBe(false)
    expect(isPositionLocalPreviewFailure(new DOMException('aborted', 'AbortError'))).toBe(false)
    expect(isPositionLocalPreviewFailure(new Error('range read failed'))).toBe(false)
    expect(isPositionLocalPreviewFailure(undefined)).toBe(false)
  })
})

describe('v2 file preview ftyp classification', () => {
  const realFixture = (name: string) => new Uint8Array(readFileSync(new URL(`../fixtures/preview/${name}`, import.meta.url)))
  const extendedFtyp = (major: string, minor: string, compatible: readonly string[], trailing: number[] = []) => {
    const enc = (b: string) => [...b].map((c) => c.charCodeAt(0))
    const boxSize = 24 + compatible.length * 4
    const bytes = new Uint8Array(Math.max(64, boxSize + trailing.length))
    const view = new DataView(bytes.buffer)
    view.setUint32(0, 1, false)
    bytes.set(enc('ftyp'), 4)
    view.setBigUint64(8, BigInt(boxSize), false)
    bytes.set(enc(major), 16)
    bytes.set(enc(minor), 20)
    compatible.forEach((brand, index) => bytes.set(enc(brand), 24 + index * 4))
    bytes.set(trailing, boxSize)
    return bytes
  }
  // Real Mp4RangePreview parser and segment generator; only the browser codec
  // check and object-URL ports are controlled for Node.
  const openReal = async (bytes: Uint8Array<ArrayBuffer>, name: string) => {
    const fixture = runtime(bytes, BigInt(bytes.byteLength))
    const urls = urlPorts({ supportsVideo: () => true })
    const outcome = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), name),
      fixture.revisions, fixture.broker, new AbortController().signal, urls.ports,
    ).then(async (preview) => {
      const current = preview.current
      await preview.close()
      return current
    }, (error: unknown) => error)
    expect(fixture.releases()).toBe(1)
    return outcome
  }

  it('reports a real ffmpeg/libaom still AVIF as an unsupported image', async () => {
    const outcome = await openReal(realFixture('still-ffmpeg-libaom.avif'), 'still.avif')
    expect(outcome).toMatchObject({ name: 'ImagePreviewError', message: 'HEIC/AVIF preview is not supported' })
    expect((outcome as Error).cause).toMatchObject({ name: 'VideoPreviewError', failure: 'no-movie-box' })
  })

  it('keeps the real AVIF image sequence on its existing video-policy error', async () => {
    await expect(openReal(realFixture('sequence-ffmpeg-libaom.avif'), 'seq.avif')).resolves.toMatchObject({
      name: 'VideoPreviewError', message: 'MP4 codec or duration is outside the preview policy',
    })
  })

  const rebranded = (major: string) => {
    const bytes = realFixture('h264-no-edit-list.mp4').slice()
    bytes.set([...major].map((c) => c.charCodeAt(0)), 8)
    for (let at = 16; at < 32; at += 4) bytes.set([109, 105, 102, 49], at)
    return bytes
  }

  it.each([
    ['real H.264 MP4', () => realFixture('h264-no-edit-list.mp4')],
    ['real H.264 re-branded mif1 with only mif1 compatible brands', () => rebranded('mif1')],
    ['real H.264 re-branded avif with only mif1 compatible brands', () => rebranded('avif')],
    ['real H.264 re-branded heic with only mif1 compatible brands', () => rebranded('heic')],
    ['real H.264 re-branded iso7 with only mif1 compatible brands', () => rebranded('iso7')],
  ] as const)('presents %s as video through the real demuxer', async (_label, make) => {
    await expect(openReal(make(), 'clip.mp4')).resolves.toMatchObject({ kind: 'video' })
  })

  it.each([
    ['extended ftyp isom with minor_version heic', extendedFtyp('isom', 'heic', ['isom', 'mp41'])],
    ['extended ftyp isom followed by free payload mif1',
      extendedFtyp('isom', '\0\0\0\0', ['isom'], [0, 0, 0, 12, 102, 114, 101, 101, 109, 105, 102, 49])],
  ] as const)('keeps %s without a movie box as a video error', async (_label, bytes) => {
    await expect(openReal(new Uint8Array(bytes), 'clip.mp4')).resolves.toMatchObject({ name: 'VideoPreviewError' })
  })

  // Real H.264 fixture re-branded to major mif1 with its video brands pushed past
  // the 64 KiB sniff window (stco offsets shifted so the file stays decodable).
  const longFtypVideo = (extended: boolean) => {
    const source = realFixture('h264-no-edit-list.mp4')
    const sourceView = new DataView(source.buffer, source.byteOffset, source.byteLength)
    const oldSize = sourceView.getUint32(0, false)
    const header = extended ? 24 : 16
    const brands = new Uint8Array(16384 * 4 + (oldSize - 16))
    brands.fill(122, 0, 16384 * 4)
    brands.set(source.subarray(16, oldSize), 16384 * 4)
    const newSize = header + brands.byteLength
    const out = new Uint8Array(newSize + source.byteLength - oldSize)
    const view = new DataView(out.buffer)
    view.setUint32(0, extended ? 1 : newSize, false)
    out.set([102, 116, 121, 112], 4)
    if (extended) view.setBigUint64(8, BigInt(newSize), false)
    out.set([109, 105, 102, 49], header - 8)
    out.set(brands, header)
    out.set(source.subarray(oldSize), newSize)
    const delta = newSize - oldSize
    for (let at = newSize; at + 4 <= out.byteLength; at++) {
      if (out[at] !== 115 || out[at + 1] !== 116 || out[at + 2] !== 99 || out[at + 3] !== 111) continue
      const count = view.getUint32(at + 8, false)
      for (let entry = 0; entry < count; entry++) {
        const offset = at + 12 + entry * 4
        view.setUint32(offset, view.getUint32(offset, false) + delta, false)
      }
    }
    return out
  }

  it.each([false, true])('presents a mif1-major MP4 whose video brands lie past the sniff window as video (extended=%s)', async (extended) => {
    await expect(openReal(longFtypVideo(extended), 'clip.mp4')).resolves.toMatchObject({ kind: 'video' })
  })

  it('reports an extended-size ftyp with a genuine HEIC major brand and no movie box as an image', async () => {
    await expect(openReal(extendedFtyp('heic', '\0\0\0\0', ['mif1', 'heic']), 'photo.heic')).resolves.toMatchObject({
      name: 'ImagePreviewError',
    })
  })

  it.each([
    ['photo.heic', 'heic', []],
    ['photo.avif', 'avif', []],
    ['photo.heif', 'mif1', ['heic', 'miaf']],
    ['ios18-hdr.heic', 'heic', ['mif1', 'MiHB', 'MiHE', 'MiPr', 'miaf', 'heic', 'tmap']],
    ['ios26-hdr.heic', 'heic', ['mif1', 'MiHB', 'MiHA', 'heix', 'MiHE', 'MiPr', 'heic', 'miaf', 'tmap']],
  ] as const)('reports %s without a movie box as an unsupported image after the MP4 scan', async (name, major, compatible) => {
    const bytes = ftypFile(major, compatible)
    const fixture = runtime(bytes, BigInt(bytes.byteLength))
    const error = await FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), name),
      fixture.revisions, fixture.broker, new AbortController().signal,
    ).catch((caught: unknown) => caught)
    expect(error).toMatchObject({ name: 'ImagePreviewError', message: 'HEIC/AVIF preview is not supported' })
    expect((error as Error).cause).toMatchObject({ name: 'VideoPreviewError', failure: 'no-movie-box' })
    expect(fixture.releases()).toBe(1)
  })

  it('keeps an ordinary MP4 brand without a movie box as a video error', async () => {
    const bytes = ftypFile('isom', ['isom', 'mp41'])
    const fixture = runtime(bytes, BigInt(bytes.byteLength))
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'clip.mp4'),
      fixture.revisions, fixture.broker, new AbortController().signal,
    )).rejects.toMatchObject({ name: 'VideoPreviewError', message: 'MP4 metadata was not found within the bounded box scan' })
    expect(fixture.releases()).toBe(1)
  })

  it.each([
    ['transport', () => new PreviewRuntimeError('Preview range returned a gap or empty slice')],
    ['abort', () => new DOMException('aborted', 'AbortError')],
    ['codec policy', () => new VideoPreviewError('MP4 codec or duration is outside the preview policy')],
  ] as const)('passes a %s failure through unchanged for a still-branded header', async (_label, make) => {
    const bytes = ftypFile('heic', ['mif1', 'heic'])
    const fixture = runtime(bytes, BigInt(bytes.byteLength))
    const failure = make()
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.byteLength), 'photo.heic'),
      fixture.revisions, fixture.broker, new AbortController().signal,
      { openVideo: async () => { throw failure } },
    )).rejects.toBe(failure)
    expect(fixture.releases()).toBe(1)
  })

  const withFreeBoxes = (head: Uint8Array, at: number, count: number) => {
    const out = new Uint8Array(head.byteLength + count * 8)
    out.set(head.subarray(0, at))
    const view = new DataView(out.buffer)
    for (let box = 0; box < count; box++) {
      view.setUint32(at + box * 8, 8, false)
      out.set([102, 114, 101, 101], at + box * 8 + 4)
    }
    out.set(head.subarray(at), at + count * 8)
    return out
  }
  const stillFtyp = () => { const bytes = ftypFile('heic', ['mif1', 'heic']); return bytes.subarray(0, 24) }

  it('keeps the untagged bounded-scan error when a moov lies past the 64-box limit', async () => {
    const source = rebranded('heic')
    const ftypEnd = new DataView(source.buffer).getUint32(0, false)
    const bytes = withFreeBoxes(source, ftypEnd, 64)
    const view = new DataView(bytes.buffer)
    for (let at = ftypEnd + 512; at + 16 <= bytes.byteLength; at++) {
      if (bytes[at] !== 115 || bytes[at + 1] !== 116 || bytes[at + 2] !== 99 || bytes[at + 3] !== 111) continue
      for (let entry = 0; entry < view.getUint32(at + 8, false); entry++) {
        view.setUint32(at + 12 + entry * 4, view.getUint32(at + 12 + entry * 4, false) + 512, false)
      }
    }
    const outcome = await openReal(bytes, 'clip.mp4')
    expect(outcome).toMatchObject({ name: 'VideoPreviewError', message: 'MP4 metadata was not found within the bounded box scan' })
    expect((outcome as VideoPreviewError).failure).toBeUndefined()
  })

  it('tags a scan that reaches EOF exactly at the 64-box limit without a moov', async () => {
    const outcome = await openReal(withFreeBoxes(stillFtyp(), 24, 63), 'photo.heic')
    expect(outcome).toMatchObject({ name: 'ImagePreviewError', message: 'HEIC/AVIF preview is not supported' })
  })

  it('does not tag a scan that stops at the box limit before EOF', async () => {
    const outcome = await openReal(withFreeBoxes(stillFtyp(), 24, 64), 'photo.heic')
    expect(outcome).toMatchObject({ name: 'VideoPreviewError', message: 'MP4 metadata was not found within the bounded box scan' })
    expect((outcome as VideoPreviewError).failure).toBeUndefined()
  })
})

describe('WebP preview reads', () => {
  it.each(['open', 'openAutomaticPhoto'] as const)('%s reads a small extended WebP without serial metadata requests', async (operation) => {
    const bytes = transparentWebp()
    // A sender may use small blocks even for a photo well within the transfer budget.
    const fixture = runtime(bytes, 8n * 1024n)
    const readRange = vi.fn(fixture.broker.readRange)
    const urls = urlPorts({ decodeImage: async () => ({ width: 512, height: 256 }) })
    const preview = await FilePreview[operation](
      fileEntry(BigInt(bytes.length), 'layer.webp'), fixture.revisions, { readRange },
      new AbortController().signal, urls.ports,
    )
    // One full range lets the broker schedule all remaining blocks together.
    expect(readRange.mock.calls.map(([, , range]) => range)).toEqual([
      byteRange(0n, BigInt(IMAGE_HEADER_BYTES)), byteRange(0n, BigInt(bytes.length)),
    ])
    expect(preview.current).toMatchObject({ kind: 'image', mimeType: 'image/webp', width: 512, height: 256 })
    expect(fixture.releases()).toBe(1)
    await preview.close()
  })

  it('keeps the remaining blocks in one read when a manual WebP fits one parallel window', async () => {
    const blockSize = 512 * 1024
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(2048, 2048, 0x10) },
      { fourCC: 'ALPH', body: new Uint8Array(1 + 2048 * 2048) },
      { fourCC: 'VP8 ', body: vp8Header(2048, 2048) },
    ])
    const fixture = runtime(bytes, BigInt(blockSize))
    const readRange = vi.fn(fixture.broker.readRange)
    const urls = urlPorts({ decodeImage: async () => ({ width: 2048, height: 2048 }) })
    const preview = await FilePreview.open(
      fileEntry(BigInt(bytes.length), 'layer.webp'), fixture.revisions, { readRange },
      new AbortController().signal, urls.ports,
    )
    expect(readRange.mock.calls.map(([, , range]) => range)).toEqual([
      byteRange(0n, BigInt(IMAGE_HEADER_BYTES)), fixture.descriptor.geometry.wholeFile(),
    ])
    expect(fixture.lane.calls).toHaveLength(1 + BLOCK_BROKER_PARALLEL_READS)
    await preview.close()
  })

  it('defers an oversized canvas without probing the first frame', async () => {
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(4000, 3000, 0x10) },
      { fourCC: 'ALPH', body: new Uint8Array(2 * IMAGE_HEADER_BYTES) },
      { fourCC: 'VP8 ', body: vp8Header(4000, 3000) },
    ])
    const fixture = runtime(bytes, BigInt(IMAGE_HEADER_BYTES))
    const decodeImage = vi.fn()
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(BigInt(bytes.length), 'large.webp'), fixture.revisions, fixture.broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toThrow(AutomaticPhotoDeferredError)
    expect(fixture.lane.calls).toEqual([0n])
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })

  it.each([
    ['dimensions', 'VP8 ', vp8Header(128, 128)],
    ['animation', 'ANMF', new Uint8Array(24)],
  ] as const)('rejects unexpected %s beyond the initial sniff before automatic decode', async (_, fourCC, body) => {
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0x10) },
      { fourCC: 'ALPH', body: new Uint8Array(2 * IMAGE_HEADER_BYTES) },
      { fourCC, body },
      { fourCC: 'VP8 ', body: vp8Header(64, 64) },
    ])
    const fixture = runtime(bytes, BigInt(IMAGE_HEADER_BYTES))
    const decodeImage = vi.fn()
    await expect(FilePreview.openAutomaticPhoto(
      fileEntry(BigInt(bytes.length), 'layer.webp'), fixture.revisions, fixture.broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toMatchObject({ name: 'AutomaticPhotoDeferredError', cause: expect.any(ImagePreviewError) })
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })

  it.each([
    ['ANIM', new Uint8Array(6)],
    ['ANMF', new Uint8Array(24)],
    ['VP8X', vp8xBody(64, 64)],
    ['VP8 ', vp8Header(64, 64)],
    ['VP8L', vp8lHeader(64, 64)],
  ] as const)('rejects trailing %s in the buffered file before decode', async (fourCC, body) => {
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64) },
      { fourCC: 'VP8 ', body: vp8Header(64, 64, true, IMAGE_HEADER_BYTES + 1) },
      { fourCC, body },
    ])
    const fixture = runtime(bytes, BigInt(IMAGE_HEADER_BYTES))
    const decodeImage = vi.fn(async () => ({ width: 64, height: 64 }))
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.length), 'still.webp'), fixture.revisions, fixture.broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toThrow(ImagePreviewError)
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })

  it('skips padded metadata around a late bitstream without further range reads', async () => {
    const iccExifXmpFlags = 0x2c
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, iccExifXmpFlags) },
      { fourCC: 'ICCP', body: new Uint8Array(IMAGE_HEADER_BYTES + 1) },
      { fourCC: 'VP8L', body: vp8lHeader(64, 64) },
      { fourCC: 'EXIF', body: new Uint8Array(IMAGE_HEADER_BYTES + 1) },
      { fourCC: 'XMP ', body: new Uint8Array(7) },
      { fourCC: 'JUNK', body: new Uint8Array(3), noPad: true },
    ])
    const fixture = runtime(bytes, BigInt(IMAGE_HEADER_BYTES))
    const readRange = vi.fn(fixture.broker.readRange)
    const urls = urlPorts({ decodeImage: async () => ({ width: 64, height: 64 }) })
    const preview = await FilePreview.openAutomaticPhoto(
      fileEntry(BigInt(bytes.length), 'still.webp'), fixture.revisions, { readRange },
      new AbortController().signal, urls.ports,
    )
    expect(readRange).toHaveBeenCalledTimes(2)
    expect(preview.imageBlob?.size).toBe(bytes.length)
    await preview.close()
  })

  it('rejects a changed canvas in the actual payload even when its frame agrees', async () => {
    const makeFile = (width: number) => buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(width, 64) },
      { fourCC: 'VP8L', body: vp8lHeader(width, 64, 0, IMAGE_HEADER_BYTES) },
    ])
    const first = makeFile(64)
    const changed = makeFile(128)
    const fixture = runtime(first, BigInt(IMAGE_HEADER_BYTES))
    const broker: BlockRangeReader = {
      async *readRange(_descriptor, _leaseId, range) {
        const source = range.end === BigInt(first.length) ? changed : first
        yield { offset: range.start, data: source.slice(Number(range.start), Number(range.end)) }
      },
    }
    const decodeImage = vi.fn()
    await expect(FilePreview.open(
      fileEntry(BigInt(first.length), 'layer.webp'), fixture.revisions, broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toThrow(ImagePreviewError)
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })

  it('checks a multi-window manual preview before a full transfer', async () => {
    const blockSize = 512 * 1024
    const frameBlock = BLOCK_BROKER_PARALLEL_READS + 1
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(64, 64, 0x10) },
      { fourCC: 'ALPH', body: new Uint8Array(frameBlock * blockSize) },
      { fourCC: 'VP8 ', body: vp8Header(128, 128) },
    ])
    const fixture = runtime(bytes, BigInt(blockSize))
    const decodeImage = vi.fn()
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.length), 'layer.webp'), fixture.revisions, fixture.broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toThrow('dimensions do not match')
    expect(fixture.lane.calls).toEqual([0n, BigInt(frameBlock)])
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })

  it('rejects inconsistent dimensions in the initial sniff before decode', async () => {
    const bytes = buildWebp([
      { fourCC: 'VP8X', body: vp8xBody(1, 1) },
      { fourCC: 'VP8 ', body: vp8Header(16_383, 16_383) },
    ])
    const fixture = runtime(bytes, BigInt(IMAGE_HEADER_BYTES))
    const decodeImage = vi.fn()
    await expect(FilePreview.open(
      fileEntry(BigInt(bytes.length), 'layer.webp'), fixture.revisions, fixture.broker,
      new AbortController().signal, { decodeImage },
    )).rejects.toThrow(ImagePreviewError)
    expect(decodeImage).not.toHaveBeenCalled()
    expect(fixture.releases()).toBe(1)
  })
})
