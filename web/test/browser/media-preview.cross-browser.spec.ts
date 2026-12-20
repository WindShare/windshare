import { expect, test, type Page } from '@playwright/test'
import { createFile } from 'mp4box'
import { transparentWebp } from '../preview/webp-fixtures'
import { BROWSER_CONTRACT_HOST_PATH } from './contract-host'

const MP4_FIXTURE_BYTES = 768 * 1024
const MP4_BLOCK_BYTES = 16 * 1024
const MP4_SAMPLE_BYTES = 9
const MP4_TIMESCALE = 1_000
const MP4_DURATION_UNITS = 2_000
const MP4_WIDTH = 16
const MP4_HEIGHT = 16
const HERO_WIDTH = 343
const HERO_HEIGHT = 361
const HERO_BYTES = 13_057

const MP4_FIXTURE_BASE64 = Buffer.from(buildDeterministicMp4Fixture()).toString('base64')

async function exerciseMediaPreview(page: Page) {
  return page.evaluate(async ({ mp4Base64, mp4BlockBytes, webpBase64 }) => {
    const previewPath = '/src/preview/preview.ts'
    const imageHeaderPath = '/src/preview/image-header.ts'
    const mp4RangePath = '/src/preview/mp4-range.ts'
    const geometryPath = '/src/content/geometry.ts'
    const brokerPath = '/src/content/broker.ts'
    const connectivityPath = '/src/connectivity/receiver-policy.ts'
    const [previewModule, imageHeaderModule, mp4RangeModule, geometryModule, brokerModule,
      connectivityModule] = await Promise.all([
      import(previewPath) as Promise<typeof import('../../src/preview/preview')>,
      import(imageHeaderPath) as Promise<typeof import('../../src/preview/image-header')>,
      import(mp4RangePath) as Promise<typeof import('../../src/preview/mp4-range')>,
      import(geometryPath) as Promise<typeof import('../../src/content/geometry')>,
      import(brokerPath) as Promise<typeof import('../../src/content/broker')>,
      import(connectivityPath) as Promise<typeof import('../../src/connectivity/receiver-policy')>,
    ])

    type CatalogFile = Extract<
    import('../../src/catalog/records').CatalogEntry,
    { kind: 'file' }
    >
    type Descriptor = import('../../src/content/records').FileRevisionDescriptor
    type RangeReader = import('../../src/content/broker').BlockRangeReader
    type BlockLane = import('../../src/content/broker').BlockLane
    type RevisionReader = import('../../src/content/session-services').RevisionReader

    interface ReadObservation {
      readonly start: number
      readonly end: number
      readonly priority: string
    }

    function equalBytes(left: Uint8Array, right: Uint8Array): boolean {
      return left.byteLength === right.byteLength && left.every((value, index) => value === right[index])
    }

    function identity(first: number): Uint8Array<ArrayBuffer> {
      const value = new Uint8Array(16)
      value[0] = first
      return value
    }

    function createRuntime(
      bytes: Uint8Array<ArrayBuffer>,
      name: string,
      identitySeed: number,
      blockBytes: number,
    ) {
      const descriptor: Descriptor = Object.freeze({
        shareInstance: identity(identitySeed),
        shareInstanceId: `share-${identitySeed}`,
        fileId: identity(identitySeed + 1),
        fileIdText: `file-${identitySeed}`,
        fileRevision: identity(identitySeed + 2),
        fileRevisionText: `revision-${identitySeed}`,
        exactSize: BigInt(bytes.byteLength),
        geometry: new geometryModule.FileGeometry(BigInt(bytes.byteLength), BigInt(blockBytes)),
      })
      const leaseId = identity(identitySeed + 3)
      const ranges: ReadObservation[] = []
      const upstreamBlocks: bigint[] = []
      let releases = 0

      const lane: BlockLane = {
        id: identitySeed,
        async fetchBlock(demand, signal) {
          signal.throwIfAborted()
          if (demand.descriptor !== descriptor || !equalBytes(demand.leaseId, leaseId)) {
            throw new Error('Preview broker received a block outside its opened revision lease')
          }
          const range = descriptor.geometry.blockPlaintext(demand.localBlockIndex)
          upstreamBlocks.push(demand.localBlockIndex)
          return Object.freeze({
            descriptor,
            localBlockIndex: demand.localBlockIndex,
            data: bytes.slice(Number(range.start), Number(range.end)),
          })
        },
      }
      const lanes = new brokerModule.LaneSet()
      lanes.add(lane, 'application-relay')
      const productionBroker = new brokerModule.BlockBroker(lanes)
      const routes = new connectivityModule.ConnectivityRouteAuthority()
      const recordingBroker: RangeReader = {
        readRange(candidate, candidateLease, range, options) {
          options?.signal?.throwIfAborted()
          if (candidate !== descriptor || !equalBytes(candidateLease, leaseId)) {
            throw new Error('Preview range escaped its opened revision lease')
          }
          const checked = descriptor.geometry.requireRange(range)
          ranges.push({
            start: Number(checked.start),
            end: Number(checked.end),
            priority: options?.priority ?? 'download',
          })
          return productionBroker.readRouteAuthorizedRange(candidate, candidateLease, checked, {
            ...options,
            routes,
          })
        },
      }
      const release = async () => { releases += 1 }
      const revisions: RevisionReader = {
        async open(fileId, signal) {
          signal?.throwIfAborted()
          if (!equalBytes(fileId, descriptor.fileId)) {
            throw new Error('Preview opened a different file identity')
          }
          return {
            descriptor,
            leaseId: leaseId.slice(),
            release,
          }
        },
      }
      const entry: CatalogFile = Object.freeze({
        kind: 'file',
        id: descriptor.fileId,
        idText: descriptor.fileIdText,
        name,
        expectedSize: descriptor.exactSize,
      })

      const blockOrder = (left: number, right: number) => left - right
      const totalBlockBytes = (total: number, block: bigint) => {
        const range = descriptor.geometry.blockPlaintext(block)
        return total + Number(range.end - range.start)
      }
      return {
        broker: recordingBroker,
        entry,
        ranges,
        releases: () => releases,
        revisions,
        upstreamBytes: () => [...new Set(upstreamBlocks)].reduce(totalBlockBytes, 0),
        upstreamBlocks: () => [...new Set(upstreamBlocks)].map(Number).sort(blockOrder),
        close: () => {
          productionBroker.close()
          lanes.close()
        },
      }
    }

    async function objectUrlIsRevoked(url: string): Promise<boolean> {
      try {
        await fetch(url)
        return false
      } catch {
        return true
      }
    }

    function previewCurrentIsCleared(preview: { readonly current: unknown }): boolean {
      try {
        return preview.current === undefined
      } catch {
        return true
      }
    }

    const heroResponse = await fetch('/src/assets/hero.png')
    if (!heroResponse.ok) throw new Error(`Repository PNG returned HTTP ${heroResponse.status}`)
    const heroBytes = new Uint8Array(await heroResponse.arrayBuffer())
    const imageRuntime = createRuntime(heroBytes, 'hero.png', 1, 16 * 1024)
    const imagePreview = await previewModule.FilePreview.open(
      imageRuntime.entry,
      imageRuntime.revisions,
      imageRuntime.broker,
      new AbortController().signal,
    )
    const image = imagePreview.current
    if (image.kind !== 'image') throw new Error('Repository PNG did not produce an image presentation')
    const imageUrlResponse = await fetch(image.url)
    const imageUrlBlob = await imageUrlResponse.blob()
    const imageUrlBytes = new Uint8Array(await imageUrlBlob.arrayBuffer())
    const element = new Image()
    element.alt = 'WindShare repository PNG evidence'
    element.src = image.url
    document.body.append(element)
    await element.decode()
    const imageRendered = {
      complete: element.complete,
      connected: element.isConnected,
      height: element.naturalHeight,
      source: element.currentSrc,
      width: element.naturalWidth,
    }
    element.remove()
    const imageReleaseAtOpen = imageRuntime.releases()
    await Promise.all([imagePreview.close(), imagePreview.close()])
    const imageCurrentCleared = previewCurrentIsCleared(imagePreview)
    const imageEvidence = {
      currentCleared: imageCurrentCleared,
      exactPayload: equalBytes(imageUrlBytes, heroBytes),
      height: image.height,
      mimeType: image.mimeType,
      objectUrl: image.url,
      objectUrlMimeType: imageUrlBlob.type,
      ranges: imageRuntime.ranges,
      releaseAtOpen: imageReleaseAtOpen,
      releaseAfterClose: imageRuntime.releases(),
      rendered: imageRendered,
      revokedAfterClose: await objectUrlIsRevoked(image.url),
      upstreamBlocks: imageRuntime.upstreamBlocks(),
      width: image.width,
    }
    imageRuntime.close()

    const webpBytes = Uint8Array.from(atob(webpBase64), (value) => value.charCodeAt(0))
    const layer = createRuntime(webpBytes, 'layer.webp', 20, imageHeaderModule.IMAGE_HEADER_BYTES)
    const photo = await previewModule.FilePreview.openAutomaticPhoto(
      layer.entry, layer.revisions, layer.broker, new AbortController().signal,
    )
    const { mimeType, width, height } = photo.current
    const webp = { mimeType, width, height, blocks: layer.upstreamBlocks() }
    await photo.close()
    layer.close()

    const binary = atob(mp4Base64)
    const mp4Bytes = Uint8Array.from(binary, (value) => value.charCodeAt(0))
    const videoRuntime = createRuntime(mp4Bytes, 'bounded-two-sample.mp4', 10, mp4BlockBytes)
    // canPlayType is intentionally outside this oracle: the production container parser,
    // authenticated broker reads, segmentation, Blob construction, and seek lifecycle are portable.
    const videoPreview = await previewModule.FilePreview.open(
      videoRuntime.entry,
      videoRuntime.revisions,
      videoRuntime.broker,
      new AbortController().signal,
      { supportsVideo: () => true },
    )
    const initial = videoPreview.current
    if (initial.kind !== 'video') throw new Error('MP4 fixture did not produce a video presentation')
    const initialResponse = await fetch(initial.url)
    const initialBlob = await initialResponse.blob()
    const releaseAtInitialSegment = videoRuntime.releases()

    const superseded = videoPreview.seek(0.25).then(
      () => ({ status: 'resolved', name: '' }),
      (error: unknown) => ({
        status: 'rejected',
        name: error instanceof DOMException ? error.name : 'UnexpectedError',
      }),
    )
    const later = await videoPreview.seek(1.5)
    if (later.kind !== 'video') throw new Error('MP4 seek changed the presentation kind')
    const supersededResult = await superseded
    const laterResponse = await fetch(later.url)
    const laterBlob = await laterResponse.blob()
    const initialRevokedAfterSeek = await objectUrlIsRevoked(initial.url)

    const rangesBeforeClose = videoRuntime.ranges.slice()
    const upstreamBlocks = videoRuntime.upstreamBlocks()
    const upstreamBytes = videoRuntime.upstreamBytes()
    await Promise.all([videoPreview.close(), videoPreview.close()])
    const videoCurrentCleared = previewCurrentIsCleared(videoPreview)
    const videoEvidence = {
      codecBoundary: 'container-range-and-blob-only',
      currentCleared: videoCurrentCleared,
      durationSeconds: initial.durationSeconds,
      fileBytes: mp4Bytes.byteLength,
      height: initial.height,
      initial: {
        blobBytes: initialBlob.size,
        blobMimeType: initialBlob.type,
        objectUrl: initial.url,
        keyframeSeconds: initial.keyframeSeconds,
      },
      initialRevokedAfterSeek,
      later: {
        blobBytes: laterBlob.size,
        blobMimeType: laterBlob.type,
        objectUrl: later.url,
        keyframeSeconds: later.keyframeSeconds,
      },
      latestRevokedAfterClose: await objectUrlIsRevoked(later.url),
      limits: {
        edgeMetadataBytes: mp4RangeModule.VIDEO_EDGE_METADATA_BYTES,
        headerSniffBytes: imageHeaderModule.IMAGE_HEADER_BYTES,
        sampleBytes: mp4RangeModule.VIDEO_SAMPLE_BYTES,
      },
      mimeType: initial.mimeType,
      ranges: rangesBeforeClose,
      releaseAtInitialSegment,
      releaseAfterClose: videoRuntime.releases(),
      superseded: supersededResult,
      upstreamBlocks,
      upstreamBytes,
      width: initial.width,
    }
    videoRuntime.close()

    return { image: imageEvidence, video: videoEvidence, webp }
  }, {
    mp4Base64: MP4_FIXTURE_BASE64, mp4BlockBytes: MP4_BLOCK_BYTES,
    webpBase64: Buffer.from(transparentWebp()).toString('base64'),
  })
}

test('runs production image decode and bounded MP4 seek semantics in the active browser', async ({ page }) => {
  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const pageOrigin = new URL(page.url()).origin
  expect(pageOrigin).toMatch(/^http:\/\/127\.0\.0\.1:\d+$/u)
  const evidence = await exerciseMediaPreview(page)
  expect(evidence.webp).toEqual({ mimeType: 'image/webp', width: 512, height: 256, blocks: [0, 1, 2] })
  expect(evidence.image).toMatchObject({
    currentCleared: true,
    exactPayload: true,
    height: HERO_HEIGHT,
    mimeType: 'image/png',
    objectUrlMimeType: 'image/png',
    releaseAtOpen: 1,
    releaseAfterClose: 1,
    revokedAfterClose: true,
    width: HERO_WIDTH,
  })
  expectSameOriginLoopbackBlob(evidence.image.objectUrl, pageOrigin)
  expect(evidence.image.rendered).toEqual({
    complete: true,
    connected: true,
    height: HERO_HEIGHT,
    source: evidence.image.objectUrl,
    width: HERO_WIDTH,
  })
  expect(evidence.image.ranges).toEqual([
    { start: 0, end: HERO_BYTES, priority: 'preview' },
  ])
  expect(evidence.image.upstreamBlocks).toEqual([0])

  expect(evidence.video).toMatchObject({
    codecBoundary: 'container-range-and-blob-only',
    currentCleared: true,
    durationSeconds: 2,
    fileBytes: MP4_FIXTURE_BYTES,
    height: MP4_HEIGHT,
    initial: {
      blobMimeType: 'video/mp4',
      keyframeSeconds: 0,
    },
    initialRevokedAfterSeek: true,
    later: {
      blobMimeType: 'video/mp4',
      keyframeSeconds: 1,
    },
    latestRevokedAfterClose: true,
    mimeType: 'video/mp4; codecs="avc1.42001e"',
    releaseAtInitialSegment: 0,
    releaseAfterClose: 1,
    superseded: { status: 'rejected', name: 'AbortError' },
    width: MP4_WIDTH,
  })
  expectSameOriginLoopbackBlob(evidence.video.initial.objectUrl, pageOrigin)
  expectSameOriginLoopbackBlob(evidence.video.later.objectUrl, pageOrigin)
  expect(evidence.video.initial.blobBytes).toBeGreaterThan(0)
  expect(evidence.video.later.blobBytes).toBeGreaterThan(0)

  const [sniff, head, tail, ...samples] = evidence.video.ranges
  expect(sniff).toEqual({
    start: 0,
    end: evidence.video.limits.headerSniffBytes,
    priority: 'preview',
  })
  expect(head).toEqual({
    start: 0,
    end: evidence.video.limits.edgeMetadataBytes,
    priority: 'preview',
  })
  expect(tail).toEqual({
    start: MP4_FIXTURE_BYTES - evidence.video.limits.edgeMetadataBytes,
    end: MP4_FIXTURE_BYTES,
    priority: 'preview',
  })
  expect(samples).toHaveLength(2)
  expect(samples.map((range) => range.end - range.start)).toEqual([
    MP4_SAMPLE_BYTES,
    MP4_SAMPLE_BYTES,
  ])
  expect(samples.every((range) => range.end - range.start <= evidence.video.limits.sampleBytes)).toBe(true)
  expect(evidence.video.ranges.some((range) => range.start === 0 && range.end === MP4_FIXTURE_BYTES))
    .toBe(false)
  expect(evidence.video.ranges.reduce((total, range) => total + range.end - range.start, 0))
    .toBeLessThan(MP4_FIXTURE_BYTES)
  expect(evidence.video.upstreamBytes).toBeLessThan(MP4_FIXTURE_BYTES)
  expect(new Set(evidence.video.upstreamBlocks).size).toBe(evidence.video.upstreamBlocks.length)
})

test('previews a JPEG whose EXIF orientation transposes its stored dimensions', async ({ page }) => {
  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const evidence = await page.evaluate(async ({ width, height }) => {
    const previewPath = '/src/preview/preview.ts'
    const previewModule = await import(previewPath) as typeof import('../../src/preview/preview')
    const geometryPath = '/src/content/geometry.ts'
    const geometryModule = await import(geometryPath) as typeof import('../../src/content/geometry')

    const canvas = document.createElement('canvas')
    canvas.width = width
    canvas.height = height
    canvas.getContext('2d')?.fillRect(0, 0, width, height)
    const encoded = await new Promise<Blob>((resolve, reject) => canvas.toBlob(
      (blob) => blob === null ? reject(new Error('Canvas JPEG encoding failed')) : resolve(blob),
      'image/jpeg',
    ))
    const jpeg = new Uint8Array(await encoded.arrayBuffer())
    // Portrait camera photos commonly store landscape pixels plus EXIF orientation 6.
    const exifOrientation6 = Uint8Array.of(
      0xff, 0xe1, 0x00, 0x22, 0x45, 0x78, 0x69, 0x66, 0x00, 0x00,
      0x4d, 0x4d, 0x00, 0x2a, 0x00, 0x00, 0x00, 0x08,
      0x00, 0x01, 0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06, 0x00, 0x00,
      0x00, 0x00, 0x00, 0x00,
    )
    const bytes = new Uint8Array(jpeg.byteLength + exifOrientation6.byteLength)
    bytes.set(jpeg.subarray(0, 2))
    bytes.set(exifOrientation6, 2)
    bytes.set(jpeg.subarray(2), 2 + exifOrientation6.byteLength)

    const identity = (first: number) => Uint8Array.of(first, ...new Uint8Array(15))
    const descriptor = Object.freeze({
      shareInstance: identity(1),
      shareInstanceId: 'share',
      fileId: identity(2),
      fileIdText: 'file',
      fileRevision: identity(3),
      fileRevisionText: 'revision',
      exactSize: BigInt(bytes.byteLength),
      geometry: new geometryModule.FileGeometry(BigInt(bytes.byteLength), 16n * 1024n),
    })
    let releases = 0
    const preview = await previewModule.FilePreview.open(
      Object.freeze({
        kind: 'file', id: descriptor.fileId, idText: 'file', name: 'portrait.jpg',
        expectedSize: descriptor.exactSize,
      }),
      {
        open: async () => ({ descriptor, leaseId: identity(4), release: async () => { releases += 1 } }),
      },
      {
        async* readRange(_revision, _lease, range) {
          yield { offset: range.start, data: bytes.slice(Number(range.start), Number(range.end)) }
        },
      },
      new AbortController().signal,
    )
    const image = preview.current
    const element = new Image()
    element.src = image.url
    await element.decode()
    const result = {
      kind: image.kind,
      width: image.width,
      height: image.height,
      rendered: { width: element.naturalWidth, height: element.naturalHeight },
      releases,
    }
    await preview.close()
    return result
  }, { width: 40, height: 20 })
  expect(evidence).toEqual({
    kind: 'image',
    width: 20,
    height: 40,
    rendered: { width: 20, height: 40 },
    releases: 1,
  })
})

function expectSameOriginLoopbackBlob(objectUrl: string, pageOrigin: string): void {
  expect(objectUrl).toMatch(/^blob:http:\/\/127\.0\.0\.1:\d+\//u)
  expect(new URL(objectUrl).protocol).toBe('blob:')
  expect(new URL(objectUrl.slice('blob:'.length)).origin).toBe(pageOrigin)
  expect(objectUrl.startsWith(`blob:${pageOrigin}/`)).toBe(true)
}

function buildDeterministicMp4Fixture(): Uint8Array<ArrayBuffer> {
  const sequenceParameterSet = Uint8Array.from([
    0x67, 0x42, 0x00, 0x1e, 0x95, 0xa8, 0x28, 0x0f, 0x00, 0x44, 0x7a, 0x10, 0x00,
    0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83, 0x19, 0x60,
  ])
  const pictureParameterSet = Uint8Array.from([0x68, 0xce, 0x3c, 0x80])
  const decoderConfiguration = new Uint8Array(
    11 + sequenceParameterSet.byteLength + pictureParameterSet.byteLength,
  )
  let offset = 0
  decoderConfiguration.set([
    1,
    0x42,
    0,
    0x1e,
    0xff,
    0xe1,
    sequenceParameterSet.byteLength >>> 8,
    sequenceParameterSet.byteLength & 0xff,
  ], offset)
  offset += 8
  decoderConfiguration.set(sequenceParameterSet, offset)
  offset += sequenceParameterSet.byteLength
  decoderConfiguration.set([
    1,
    pictureParameterSet.byteLength >>> 8,
    pictureParameterSet.byteLength & 0xff,
  ], offset)
  offset += 3
  decoderConfiguration.set(pictureParameterSet, offset)

  const file = createFile()
  const trackId = file.addTrack({
    avcDecoderConfigRecord: decoderConfiguration.buffer,
    brands: ['isom', 'iso6', 'avc1'],
    duration: MP4_DURATION_UNITS,
    height: MP4_HEIGHT,
    media_duration: MP4_DURATION_UNITS,
    timescale: MP4_TIMESCALE,
    type: 'avc1',
    width: MP4_WIDTH,
  })
  file.addSample(trackId, avcSample(1), {
    cts: 0,
    dts: 0,
    duration: MP4_TIMESCALE,
    is_sync: true,
  })
  file.addSample(trackId, avcSample(9), {
    cts: MP4_TIMESCALE,
    dts: MP4_TIMESCALE,
    duration: MP4_TIMESCALE,
    is_sync: true,
  })
  const stream = file.getBuffer()
  const core = new Uint8Array(stream.buffer, 0, stream.byteLength)
  if (core.byteLength + 8 >= MP4_FIXTURE_BYTES) {
    throw new Error('Generated MP4 core leaves no room for the bounded-read fixture padding')
  }
  const bytes = new Uint8Array(MP4_FIXTURE_BYTES)
  bytes.set(core)
  const freeBytes = bytes.byteLength - core.byteLength
  new DataView(bytes.buffer).setUint32(core.byteLength, freeBytes, false)
  bytes.set([0x66, 0x72, 0x65, 0x65], core.byteLength + 4)
  return bytes
}

function avcSample(seed: number): Uint8Array<ArrayBuffer> {
  return Uint8Array.from([0, 0, 0, 5, 0x65, seed, seed + 1, seed + 2, seed + 3])
}
