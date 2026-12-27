import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'
import { createFile, type MP4BoxBuffer, type Sample } from 'mp4box'

import {
  Mp4RangePreview,
  VIDEO_EDGE_METADATA_BYTES,
  VideoPreviewError,
  type PreviewRangeSource,
} from '../../src/preview/mp4-range'
import type { ByteRange } from '../../src/content/geometry'

function fixture(name: string): Uint8Array<ArrayBuffer> {
  return new Uint8Array(readFileSync(new URL(`../fixtures/preview/${name}`, import.meta.url)))
}

function box(bytes: Uint8Array, offset: number, size: number, type: string): void {
  new DataView(bytes.buffer).setUint32(offset, size, false)
  bytes.set([...type].map((value) => value.charCodeAt(0)), offset + 4)
}

// Offset of the first box of this type at any depth, found by its fourcc.
function findBox(bytes: Uint8Array, type: string): number {
  const code = [...type].map((value) => value.charCodeAt(0))
  for (let offset = 4; offset + 4 <= bytes.byteLength; offset += 1) {
    if (code.every((value, index) => bytes[offset + index] === value)) return offset - 4
  }
  return -1
}

async function segmentSamples(bytes: Uint8Array): Promise<Sample[]> {
  const file = createFile()
  let trackId: number | undefined
  file.onReady = (info) => { trackId = info.videoTracks[0]?.id }
  const buffer = bytes.slice().buffer as MP4BoxBuffer
  buffer.fileStart = 0
  file.appendBuffer(buffer)
  file.flush()
  if (trackId === undefined) throw new Error('Segment has no video track')
  return file.getTrackSamplesInfo(trackId)
}

class RecordedSource implements PreviewRangeSource {
  readonly exactSize: bigint
  readonly ranges: ByteRange[] = []
  readonly #bytes: Uint8Array<ArrayBuffer>

  constructor(bytes: Uint8Array<ArrayBuffer>) {
    this.#bytes = bytes
    this.exactSize = BigInt(bytes.byteLength)
  }

  async read(range: ByteRange, signal: AbortSignal): Promise<Uint8Array<ArrayBuffer>> {
    signal.throwIfAborted()
    this.ranges.push(range)
    return this.#bytes.slice(Number(range.start), Number(range.end))
  }
}

describe('v2 MP4 bounded range parser', () => {
  it('jumps over mdat without reading the full file and probes both metadata edges', async () => {
    const bytes = new Uint8Array(1 << 20)
    box(bytes, 0, 24, 'ftyp')
    box(bytes, 24, bytes.byteLength - 32, 'mdat')
    box(bytes, bytes.byteLength - 8, 8, 'moov')
    const source = new RecordedSource(bytes)

    await expect(Mp4RangePreview.open(source, new AbortController().signal))
      .rejects.toBeInstanceOf(VideoPreviewError)
    expect(source.ranges).toEqual([
      { start: 0n, end: 256n * 1024n },
      {
        start: BigInt(bytes.byteLength - 256 * 1024),
        end: BigInt(bytes.byteLength),
      },
    ])
    expect(source.ranges.every((range) => range.end - range.start <= 256n * 1024n)).toBe(true)
    expect(source.ranges.some((range) => range.start === 0n && range.end === BigInt(bytes.byteLength)))
      .toBe(false)
  })

  it('rejects invalid top-level geometry before media decode', async () => {
    const bytes = new Uint8Array(1_024)
    box(bytes, 0, 24, 'ftyp')
    box(bytes, 24, 2_000, 'mdat')
    const source = new RecordedSource(bytes)
    await expect(Mp4RangePreview.open(source, new AbortController().signal))
      .rejects.toThrow('invalid size')
  })
})

describe('v2 MP4 edit-list presentation time', () => {
  async function openFixture(name: string): Promise<Mp4RangePreview> {
    return Mp4RangePreview.open(new RecordedSource(fixture(name)), new AbortController().signal)
  }

  async function seekPositions(targets: readonly number[], name = 'h264-bframes-edit-list.mp4'): Promise<number[]> {
    const signal = new AbortController().signal
    const preview = await openFixture(name)
    const positions: number[] = []
    for (const target of targets) positions.push((await preview.segmentAt(target, signal)).keyframeSeconds)
    return positions
  }

  function expectPositions(actual: readonly number[], expected: readonly number[]): void {
    expect(actual).toHaveLength(expected.length)
    for (const [index, value] of expected.entries()) expect(actual[index]).toBeCloseTo(value, 6)
  }

  // `ffmpeg -f lavfi -i testsrc=size=64x64:rate=10 -t 2 -c:v libx264 -g 10 -bf 2
  // -pix_fmt yuv420p -fflags +bitexact -map_metadata -1`: keyframes are presented
  // at 0 s and 1 s, and B-frames shift composition time by 0.2 s in the edit list.
  it('seeks and reports keyframes on the presentation timeline', async () => {
    const [start, second, afterSecond, end] = await seekPositions([0, 1, 1.1, 2])
    expect(start).toBeCloseTo(0, 6)
    expect(second).toBeCloseTo(1, 6)
    expect(afterSecond).toBeCloseTo(1, 6)
    // The authenticated duration ends after the last raw decode-order sample.
    expect(end).toBeCloseTo(1, 6)
  })

  // Same encode with `-itsoffset 0.5` before `-i`: a 0.5 s empty edit precedes
  // the 0.2 s B-frame shift, so keyframes are presented at 0.5 s and 1.5 s.
  it('places keyframes after a leading empty edit', async () => {
    expectPositions(await seekPositions([0, 0.4, 1.4, 1.5, 2], 'h264-leading-empty-edit.mp4'),
      [0.5, 0.5, 0.5, 1.5, 1.5])
  })

  // Same encode with `-bf 0 -use_editlist 0`: no edit list, composition time is
  // presentation time, and positions match the raw keyframe times.
  it('keeps raw keyframe times when the file has no edit list', async () => {
    expectPositions(await seekPositions([0, 0.9, 1, 1.5, 2], 'h264-no-edit-list.mp4'), [0, 0, 1, 1, 1])
  })

  // A 3 s `-g 10 -bf 2` encode copied with `-ss 0.5 -c copy`: the edit list hides
  // the keyframe before the cut (presented at -0.5 s), so the first keyframe on
  // the timeline is 0.5 s. Reporting 0 would leave the browser waiting forever.
  it('skips a head-trimmed keyframe that is presented before zero', async () => {
    expectPositions(await seekPositions([0, 0.4, 0.5, 1, 1.5, 2.5], 'h264-head-trimmed.mp4'),
      [0.5, 0.5, 0.5, 0.5, 1.5, 1.5])
  })

  // 29.97 fps `-t 2 -g 28 -bf 2` copied with `-ss 0.685 -c copy` (timescale 30000,
  // edit media_time 22552). The first visible keyframe has cts 30030, so it is at
  // 7478/30000 s. 30030 / 30000 * 30000 < 30030 in float math, so seeking mp4box
  // to exactly cts / timescale picks the hidden keyframe before it.
  it('selects the first visible keyframe when cts / timescale rounds down', async () => {
    expectPositions(await seekPositions([0, 0.2, 0.5, 1.2], 'h264-ntsc-head-trimmed-float.mp4'),
      [7_478 / 30_000, 7_478 / 30_000, 7_478 / 30_000, 35_506 / 30_000])
    expect(7_478 / 30_000).toBeCloseTo(0.249267, 6)
  })

  // `-itsoffset 0.1234 -f lavfi -i testsrc=size=64x64:rate=30 -t 2 -g 30 -bf 2
  // -video_track_timescale 600`: the empty edit is 133 ms in the 1000 Hz movie
  // timescale, which the track presents as 80 ticks (80/600 s), followed by the
  // 40-tick B-frame shift. Keyframes are at 80/600 s and 680/600 s.
  it('rounds a leading empty edit to track-timescale ticks', async () => {
    expectPositions(await seekPositions([0, 0.14, 1.13, 1.14, 2], 'h264-ts600-empty-edit.mp4'),
      [80 / 600, 80 / 600, 80 / 600, 680 / 600, 680 / 600])
  })

  // 30 fps `-t 3 -g 30 -bf 2` (timescale 15360) copied with `-ss 0.5 -c copy`:
  // edit media_time 8704, keyframes at 7680/15360 = 0.5 s and 1.5 s. A seek
  // exactly on 1.5 s must not fall back a whole GOP to 0.5 s.
  it('selects a keyframe the seek lands on exactly with a nonzero offset', async () => {
    expectPositions(await seekPositions([0, 0.5, 1.49, 1.5, 2.5], 'h264-head-trimmed-on-keyframe.mp4'),
      [0.5, 0.5, 0.5, 1.5, 1.5])
  })

  // Same source copied with `-ss 0.77 -c copy`: edit media_time 12851 is not a
  // multiple of the 512-tick frame, so keyframes are at 3533/15360 s and
  // 18893/15360 s (Chromium presents them there; ffprobe rounds to 0.2 s).
  it('keeps the exact tick offset when the cut is not on a frame boundary', async () => {
    expectPositions(await seekPositions([0, 0.2, 1.2, 1.24, 2.2], 'h264-head-trimmed-mid-frame.mp4'),
      [3_533 / 15_360, 3_533 / 15_360, 3_533 / 15_360, 18_893 / 15_360, 18_893 / 15_360])
  })

  // `-f lavfi -i testsrc=size=64x64:rate=30000/1001 -t 2.1 -g 30 -bf 2
  // -video_track_timescale 30000`: keyframes at 0, 30030 and 60060 ticks. In
  // float math 1.001 * 30000 < 30030, which used to fall back to 0 s.
  it('selects 29.97 fps keyframes at their exact tick', async () => {
    expectPositions(await seekPositions([0, 1, 1.001, 2, 2.002, 2.1], 'h264-ntsc-30000.mp4'),
      [0, 0, 1.001, 1.001, 2.002, 2.002])
  })

  // Slider-style 0.1 s steps: every step reports the last keyframe at or before
  // it (or the first visible keyframe before it), never one a GOP earlier.
  it.each([
    ['h264-bframes-edit-list.mp4', [0, 1]],
    ['h264-leading-empty-edit.mp4', [0.5, 1.5]],
    ['h264-head-trimmed.mp4', [0.5, 1.5]],
    ['h264-head-trimmed-on-keyframe.mp4', [0.5, 1.5]],
    ['h264-head-trimmed-mid-frame.mp4', [3_533 / 15_360, 18_893 / 15_360]],
    ['h264-ntsc-head-trimmed-float.mp4', [7_478 / 30_000, 35_506 / 30_000]],
    ['h264-ntsc-30000.mp4', [0, 1.001, 2.002]],
    ['h264-ts600-empty-edit.mp4', [80 / 600, 680 / 600]],
  ] as const)('sweeps 0.1 s steps over %s without GOP jumps', async (name, keyframes) => {
    const preview = await openFixture(name)
    const steps = Math.floor(preview.metadata.durationSeconds * 10 + 1e-9)
    const targets = Array.from({ length: steps + 1 }, (_, step) => step / 10)
    const expected = targets.map((target) =>
      keyframes.findLast((keyframe) => keyframe <= target + 1e-9) ?? keyframes[0])
    expectPositions(await seekPositions(targets, name), expected)
  })

  // The only keyframe is pre-roll at -0.5 s. Showing it would expose a frame
  // excluded from the clip, even though its compressed bytes remain in the file.
  it('rejects a clip whose edit list hides every keyframe', async () => {
    await expect(openFixture('h264-head-trimmed-single-keyframe.mp4'))
      .rejects.toThrow(new VideoPreviewError('MP4 has no keyframe on its presentation timeline'))
  })

  it('rejects an entirely empty edit list instead of falling back to unedited media', async () => {
    const bytes = fixture('h264-bframes-edit-list.mp4')
    const elst = findBox(bytes, 'elst')
    expect(elst).toBeGreaterThanOrEqual(0)
    // A media_time of -1 makes the sole edit a gap.
    new DataView(bytes.buffer).setInt32(elst + 20, -1, false)
    await expect(Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal))
      .rejects.toThrow(new VideoPreviewError('MP4 edit list contains no media'))
  })

  // Same `h264-no-edit-list.mp4` with its stss entry count patched to zero:
  // no sample is a keyframe, so open rejects it before any seek.
  it('rejects a file without a presentable keyframe at open', async () => {
    const bytes = fixture('h264-no-edit-list.mp4')
    const stss = findBox(bytes, 'stss')
    new DataView(bytes.buffer).setUint32(stss + 12, 0, false)
    await expect(Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal))
      .rejects.toThrow(new VideoPreviewError('MP4 has no keyframe on its presentation timeline'))
  })

  // Source keyframes keep their presentation positions while each independent
  // decoder fragment starts at zero. The no-B-frame fixtures are
  // `-f lavfi -i testsrc=size=64x64:rate=10 -c:v libx264 -g 10 -bf 0 -pix_fmt
  // yuv420p -fflags +bitexact -map_metadata -1`, with `-itsoffset 0.5` before
  // `-i` and `-t 2` (leading empty edit: keyframes at 0.5 s and 1.5 s, raw cts
  // 0 and 1 s), or `-t 3` copied with `-ss 0.5 -c copy` (head-trimmed:
  // keyframes at 0.5 s and 1.5 s, raw cts 1 and 2 s).
  it.each([
    ['h264-bframes-edit-list.mp4', 0, 0, 2_048 / 10_240],
    ['h264-bframes-edit-list.mp4', 1.5, 1, 12_288 / 10_240],
    ['h264-leading-empty-edit.mp4', 0, 0.5, 2_048 / 10_240],
    ['h264-leading-empty-edit-no-bframes.mp4', 0, 0.5, 0],
    ['h264-leading-empty-edit-no-bframes.mp4', 1.5, 1.5, 1],
    ['h264-head-trimmed.mp4', 0, 0.5, 12_288 / 10_240],
    ['h264-head-trimmed-no-bframes.mp4', 0, 0.5, 1],
    ['h264-head-trimmed-no-bframes.mp4', 1.5, 1.5, 2],
    ['h264-no-edit-list.mp4', 1, 1, 1],
  ] as const)('normalizes %s at %f s while preserving position %f s and source frame %f s', async (name, target, position, frame) => {
    const preview = await openFixture(name)
    const segment = await preview.segmentAt(target, new AbortController().signal)
    expect(segment.keyframeSeconds).toBeCloseTo(position, 9)
    expect(segment.decodeSeconds).toBe(0)
    const bytes = new Uint8Array(await segment.bytes.arrayBuffer())
    expect(findBox(fixture(name), 'edts') >= 0 || name === 'h264-no-edit-list.mp4').toBe(true)
    expect(findBox(bytes, 'edts')).toBe(-1)
    const samples = await segmentSamples(bytes)
    expect(samples).toHaveLength(1)
    const original = fixture(name)
    const selected = (await segmentSamples(original)).find((sample) => sample.cts === Math.round(frame * 10_240))!
    expect(samples[0]).toMatchObject({ is_sync: true, dts: 0, cts: 0, duration: selected.duration })
    expect(bytes.slice(samples[0]!.offset, samples[0]!.offset + samples[0]!.size))
      .toEqual(original.slice(selected.offset, selected.offset + selected.size))
  })

  // Open-GOP x264 (`-t 3 -g 12 -bf 2 -x264-params
  // open-gop=1:scenecut=0:b-pyramid=0:b-adapt=0`) copied with `-frames:v 13`:
  // decode order ends with the keyframe at 1.2 s followed only by its two
  // leading B-frames, so the last decode-order sample ends at that keyframe's
  // cts. mp4box's time-based seek skips a track whose last sample ends before
  // the target and silently keeps sample 0; the seek must still reach it.
  it('reaches a last keyframe followed only by its leading frames', async () => {
    const signal = new AbortController().signal
    const preview = await openFixture('h264-open-gop-leading-tail.mp4')
    for (const target of [1.2, 1.3]) {
      const segment = await preview.segmentAt(target, signal)
      expect(segment.keyframeSeconds).toBeCloseTo(1.2, 9)
      expect(segment.decodeSeconds).toBe(0)
      const samples = await segmentSamples(new Uint8Array(await segment.bytes.arrayBuffer()))
      expect(samples).toMatchObject([{ is_sync: true, dts: 0, cts: 0 }])
    }
    expect((await preview.segmentAt(1.1, signal)).keyframeSeconds).toBe(0)
  })
})

describe('v2 MP4 visible media window', () => {
  const signal = new AbortController().signal
  const V0_EDIT_BYTES = 12

  function editListFixture(name: string, count: number): Uint8Array<ArrayBuffer> {
    const bytes = fixture(name)
    const list = findBox(bytes, 'elst')
    if (count === 0) {
      expect(list).toBe(-1)
      return bytes
    }
    expect(list).toBeGreaterThanOrEqual(0)
    const view = new DataView(bytes.buffer)
    expect(view.getUint8(list + 8)).toBe(0)
    const extra = (count - view.getUint32(list + 12)) * V0_EDIT_BYTES
    if (extra === 0) return bytes

    // Resizing a tail moov leaves the original H.264 sample offsets intact.
    expect(findBox(bytes, 'moov')).toBeGreaterThan(findBox(bytes, 'mdat'))
    const oldEnd = list + view.getUint32(list)
    for (const type of ['moov', 'trak', 'edts', 'elst']) {
      const start = findBox(bytes, type)
      view.setUint32(start, view.getUint32(start) + extra)
    }
    view.setUint32(list + 12, count)
    const resized = new Uint8Array(bytes.length + extra)
    resized.set(bytes.subarray(0, list + 16))
    resized.set(bytes.subarray(oldEnd), oldEnd + extra)
    return resized
  }

  function clip(name: string, movieDurationMs: number, edits: readonly {
    durationMs: number
    mediaStartTicks: number
    rateInteger?: number
    rateFraction?: number
  }[]): RecordedSource {
    const bytes = editListFixture(name, edits.length)
    const view = new DataView(bytes.buffer)
    const movie = findBox(bytes, 'mvhd')
    const track = findBox(bytes, 'tkhd')
    expect(view.getUint32(movie + 20)).toBe(1000)
    view.setUint32(movie + 24, movieDurationMs)
    view.setUint32(track + 28, movieDurationMs)
    const list = findBox(bytes, 'elst')
    for (const [index, edit] of edits.entries()) {
      const entry = list + 16 + index * V0_EDIT_BYTES
      view.setUint32(entry, edit.durationMs)
      view.setInt32(entry + 4, edit.mediaStartTicks)
      view.setInt16(entry + 8, edit.rateInteger ?? 1)
      view.setInt16(entry + 10, edit.rateFraction ?? 0)
    }
    return new RecordedSource(bytes)
  }

  it('rejects a cut with its only candidate exactly at the excluded end', async () => {
    // [0.25, 0.5) at 12288 Hz contains neither sync sample (0 and 6144).
    const source = clip('h264-open-gop-signed-cts.mp4', 250, [{ durationMs: 250, mediaStartTicks: 3072 }])
    await expect(Mp4RangePreview.open(source, signal))
      .rejects.toThrow(new VideoPreviewError('MP4 has no keyframe on its presentation timeline'))
  })

  it.each([
    ['no edit', 'h264-no-edit-list.mp4', 1000, []],
    ['edit ends first', 'h264-open-gop-signed-cts.mp4', 501, [{ durationMs: 500, mediaStartTicks: 0 }]],
    ['track ends first', 'h264-open-gop-signed-cts.mp4', 500, [{ durationMs: 501, mediaStartTicks: 0 }]],
    ['trailing gap', 'h264-leading-empty-edit-no-bframes.mp4', 1500, [
      { durationMs: 1000, mediaStartTicks: 0 }, { durationMs: 500, mediaStartTicks: -1 },
    ]],
  ] as const)('allows a seek to the end but keeps the last visible keyframe (%s)', async (_, name, ms, edits) => {
    const preview = await Mp4RangePreview.open(clip(name, ms, edits), signal)
    expect(preview.metadata.durationSeconds).toBe(ms / 1000)
    expect((await preview.segmentAt(ms / 1000, signal)).keyframeSeconds).toBe(0)
    await expect(preview.segmentAt((ms + 1) / 1000, signal)).rejects.toThrow(VideoPreviewError)
  })

  it('keeps the last integer tick before a fractional edit end', async () => {
    // 1001 ms spans 10250.24 ticks. The second sync sample at 12288 is still visible.
    const source = clip('h264-bframes-edit-list.mp4', 1001, [{ durationMs: 1001, mediaStartTicks: 2038 }])
    const preview = await Mp4RangePreview.open(source, signal)
    expect((await preview.segmentAt(1.001, signal)).keyframeSeconds).toBe(10250 / 10240)
  })

  it.each([
    ['an exact join', 1500, [{ durationMs: 1000, mediaStartTicks: 0 }, { durationMs: 500, mediaStartTicks: 10240 }]],
    ['a trailing gap', 2000, [{ durationMs: 1500, mediaStartTicks: 0 }, { durationMs: 500, mediaStartTicks: -1 }]],
  ] as const)('keeps both visible keyframes with %s', async (_, durationMs, edits) => {
    const source = clip('h264-leading-empty-edit-no-bframes.mp4', durationMs, edits)
    const preview = await Mp4RangePreview.open(source, signal)
    expect((await preview.segmentAt(0.99, signal)).keyframeSeconds).toBe(0)
    expect((await preview.segmentAt(1, signal)).keyframeSeconds).toBe(1)
    expect((await preview.segmentAt(durationMs / 1000, signal)).keyframeSeconds).toBe(1)
  })

  it('preserves source trim and presentation delay across contiguous edits surrounded by gaps', async () => {
    const gap = { durationMs: 125, mediaStartTicks: -1 }
    const source = clip('h264-leading-empty-edit.mp4', 2000, [
      gap, gap,
      { durationMs: 500, mediaStartTicks: 2048 },
      { durationMs: 500, mediaStartTicks: 7168 },
      { durationMs: 500, mediaStartTicks: 12288 },
      gap, gap,
    ])
    const preview = await Mp4RangePreview.open(source, signal)
    expect(preview.metadata.durationSeconds).toBe(2)
    expect((await preview.segmentAt(0, signal)).keyframeSeconds).toBe(0.25)
    expect((await preview.segmentAt(2, signal)).keyframeSeconds).toBe(1.25)
  })

  it.each([
    // At 600 Hz, rounding 79.2 ticks down would admit a sync sample at the source cut.
    { gapMs: 132, durationMs: 1000, startTicks: 40, firstTick: 79 },
    // Rounding 79.8 up would put the second sync sample exactly at the presentation end.
    { gapMs: 133, durationMs: 1002, startTicks: 39, firstTick: 81 },
  ])('keeps both cut boundaries after rounding a $gapMs ms gap', async ({ gapMs, durationMs, startTicks, firstTick }) => {
    // Appending blank time must never make another keyframe visible.
    for (const tailMs of [0, 500]) {
      const source = clip('h264-ts600-empty-edit.mp4', gapMs + durationMs + tailMs, [
        { durationMs: gapMs, mediaStartTicks: -1 },
        { durationMs, mediaStartTicks: startTicks },
        ...(tailMs ? [{ durationMs: tailMs, mediaStartTicks: -1 }] : []),
      ])
      const preview = await Mp4RangePreview.open(source, signal)
      const end = await preview.segmentAt(preview.metadata.durationSeconds, signal)
      expect(end.keyframeSeconds).toBe(firstTick / 600)
    }
  })

  it.each([
    ['overlap', 1000, { mediaStartTicks: 10239 }],
    ['jump', 1000, { mediaStartTicks: 10241 }],
    ['rounded join', 1001, { mediaStartTicks: 10250 }],
    ['non-unit rate', 1000, { mediaStartTicks: 10240, rateFraction: 1 }],
    ['zero duration', 1000, { mediaStartTicks: 10240, durationMs: 0 }],
  ] as const)('declines an invalid second edit (%s)', async (_, durationMs, next) => {
    const source = clip('h264-leading-empty-edit-no-bframes.mp4', 1500, [
      { durationMs, mediaStartTicks: 0 },
      { durationMs: 1500 - durationMs, ...next },
    ])
    await expect(Mp4RangePreview.open(source, signal)).rejects.toThrow(VideoPreviewError)
  })

  it('declines an interior gap even when source media is continuous', async () => {
    const source = clip('h264-leading-empty-edit-no-bframes.mp4', 2000, [
      { durationMs: 1000, mediaStartTicks: 0 },
      { durationMs: 500, mediaStartTicks: -1 },
      { durationMs: 500, mediaStartTicks: 10240 },
    ])
    await expect(Mp4RangePreview.open(source, signal)).rejects.toThrow(VideoPreviewError)
  })

  it('declines repeated media instead of showing a frame outside both edits', async () => {
    const repeat = { durationMs: 750, mediaStartTicks: 0 }
    const source = clip('h264-leading-empty-edit-no-bframes.mp4', 1500, [repeat, repeat])
    await expect(Mp4RangePreview.open(source, signal)).rejects.toThrow(VideoPreviewError)
  })

  it.each([{ durationMs: 0, mediaStartTicks: 0 }, { durationMs: 500, mediaStartTicks: -2 }])(
    'declines an invalid media interval %j', async edit => {
      const source = clip('h264-open-gop-signed-cts.mp4', 500, [edit])
      await expect(Mp4RangePreview.open(source, signal)).rejects.toThrow(VideoPreviewError)
    },
  )

  it.each([{ rateInteger: 0 }, { rateInteger: 2 }, { rateFraction: 1 }])(
    'declines a media edit with a non-unit rate %j', async rate => {
      const source = clip('h264-bframes-edit-list.mp4', 2000, [{ durationMs: 2000, mediaStartTicks: 2048, ...rate }])
      await expect(Mp4RangePreview.open(source, signal)).rejects.toThrow(VideoPreviewError)
    },
  )
})

describe('v2 MP4 edge metadata window reuse', () => {
  const base = fixture('h264-no-edit-list.mp4')
  const topLevelBoxes = new Map<string, { readonly start: number; readonly end: number }>()
  const baseView = new DataView(base.buffer, base.byteOffset, base.byteLength)
  for (let offset = 0; offset < base.byteLength;) {
    const boxSize = baseView.getUint32(offset, false)
    const type = String.fromCharCode(...base.subarray(offset + 4, offset + 8))
    topLevelBoxes.set(type, { start: offset, end: offset + boxSize })
    offset += boxSize
  }
  const ftypEnd = topLevelBoxes.get('ftyp')!.end
  const { start: mdatOffset, end: mdatEnd } = topLevelBoxes.get('mdat')!
  const { start: moovOffset, end: moovEnd } = topLevelBoxes.get('moov')!
  const moovSize = moovEnd - moovOffset

  function makeTailMoovMp4(targetSize: number, extraMoovPadding = 0): Uint8Array<ArrayBuffer> {
    const newMoovSize = moovSize + extraMoovPadding
    const mdatPad = targetSize - base.byteLength - extraMoovPadding
    const out = new Uint8Array(targetSize)
    const view = new DataView(out.buffer)
    out.set(base.subarray(0, mdatEnd), 0)
    view.setUint32(mdatOffset, mdatEnd - mdatOffset + mdatPad, false)
    const newMoovOffset = mdatEnd + mdatPad
    out.set(base.subarray(moovOffset), newMoovOffset)
    if (extraMoovPadding > 0) {
      view.setUint32(newMoovOffset, newMoovSize, false)
      box(out, newMoovOffset + moovSize, extraMoovPadding, 'free')
    }
    return out
  }

  function makeHeadMoovMp4(targetSize: number, extraMoovPadding = 0): Uint8Array<ArrayBuffer> {
    const newMoovSize = moovSize + extraMoovPadding
    const moovCopy = new Uint8Array(newMoovSize)
    const moovView = new DataView(moovCopy.buffer)
    moovCopy.set(base.subarray(moovOffset), 0)
    moovView.setUint32(0, newMoovSize, false)
    if (extraMoovPadding > 0) box(moovCopy, moovSize, extraMoovPadding, 'free')
    const newMdatOffset = ftypEnd + newMoovSize
    const delta = newMdatOffset - mdatOffset
    const stco = findBox(moovCopy, 'stco')
    const count = moovView.getUint32(stco + 12, false)
    for (let index = 0; index < count; index += 1) {
      const entryOffset = stco + 16 + index * 4
      moovView.setUint32(entryOffset, moovView.getUint32(entryOffset, false) + delta, false)
    }
    const out = new Uint8Array(targetSize)
    const view = new DataView(out.buffer)
    out.set(base.subarray(0, ftypEnd), 0)
    out.set(moovCopy, ftypEnd)
    out.set(base.subarray(mdatOffset, mdatEnd), newMdatOffset)
    view.setUint32(newMdatOffset, targetSize - newMdatOffset, false)
    return out
  }

  it('skips the tail probe when a faststart moov fits inside the head window', async () => {
    const bytes = makeHeadMoovMp4(1 << 20)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)

    expect(source.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
    ])
    expect((await preview.segmentAt(0, signal)).keyframeSeconds).toBe(0)
  })

  it('fetches only the uncovered suffix without probing tail when faststart moov exceeds head', async () => {
    const moovTarget = 300 * 1024
    const bytes = makeHeadMoovMp4(1 << 20, moovTarget - moovSize)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)

    expect(source.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
      { start: BigInt(VIDEO_EDGE_METADATA_BYTES), end: BigInt(ftypEnd + moovTarget) },
    ])
    expect((await preview.segmentAt(0, signal)).keyframeSeconds).toBe(0)
  })

  it.each([
    ['compact tail moov', 0],
    ['128 KiB tail moov', 128 * 1024 - moovSize],
  ] as const)('lazily probes and reuses the tail window for %s without a duplicate read', async (_label, pad) => {
    const bytes = makeTailMoovMp4(1 << 20, pad)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)

    expect(source.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
      { start: BigInt(bytes.byteLength - VIDEO_EDGE_METADATA_BYTES), end: BigInt(bytes.byteLength) },
    ])
    const segment = await preview.segmentAt(0, signal)
    expect(segment.keyframeSeconds).toBe(0)
    expect(segment.bytes.size).toBeGreaterThan(0)
  })

  it('reads an oversized tail moov in one contiguous range instead of probing tail first', async () => {
    const moovTarget = 300 * 1024
    const bytes = makeTailMoovMp4(1 << 20, moovTarget - moovSize)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)

    const moovStart = BigInt(bytes.byteLength - moovTarget)
    expect(source.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
      { start: moovStart, end: moovStart + 16n },
      { start: moovStart, end: BigInt(bytes.byteLength) },
    ])
    expect((await preview.segmentAt(0, signal)).keyframeSeconds).toBe(0)
  })

  it('keeps head and tail disjoint on medium files (256..512 KiB)', async () => {
    const size = 400 * 1024
    const signal = new AbortController().signal

    const headMoov = makeHeadMoovMp4(size, 290 * 1024 - moovSize)
    const headSource = new RecordedSource(headMoov)
    const headPreview = await Mp4RangePreview.open(headSource, signal)
    expect(headSource.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
      { start: BigInt(VIDEO_EDGE_METADATA_BYTES), end: BigInt(ftypEnd + 290 * 1024) },
    ])
    expect((await headPreview.segmentAt(0, signal)).keyframeSeconds).toBe(0)

    const tailMoov = makeTailMoovMp4(size, 100 * 1024 - moovSize)
    const tailSource = new RecordedSource(tailMoov)
    const tailPreview = await Mp4RangePreview.open(tailSource, signal)
    expect(tailSource.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
      { start: BigInt(VIDEO_EDGE_METADATA_BYTES), end: BigInt(size) },
    ])
    expect((await tailPreview.segmentAt(0, signal)).keyframeSeconds).toBe(0)
  })

  it('splices head, an uncovered middle gap, and tail when moov straddles both edge windows', async () => {
    const gap = 8
    const size = 2 * VIDEO_EDGE_METADATA_BYTES + gap
    const headOverlap = 4
    const moovTarget = VIDEO_EDGE_METADATA_BYTES + gap + headOverlap
    const bytes = makeTailMoovMp4(size, moovTarget - moovSize)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)

    const headEnd = BigInt(VIDEO_EDGE_METADATA_BYTES)
    const tailStart = BigInt(VIDEO_EDGE_METADATA_BYTES + gap)
    expect(source.ranges).toEqual([
      { start: 0n, end: headEnd },
      { start: tailStart, end: BigInt(size) },
      { start: headEnd, end: tailStart },
      { start: headEnd, end: tailStart },
    ])
    expect((await preview.segmentAt(0, signal)).keyframeSeconds).toBe(0)
  })

  it('skips the tail probe when a box jumps straight to EOF without a moov box', async () => {
    const bytes = new Uint8Array(1 << 20)
    box(bytes, 0, 24, 'ftyp')
    box(bytes, 24, bytes.byteLength - 24, 'mdat')
    const source = new RecordedSource(bytes)

    const error = await Mp4RangePreview.open(source, new AbortController().signal)
      .catch((caught: unknown) => caught)
    expect(error).toMatchObject({ name: 'VideoPreviewError', failure: 'no-movie-box' })
    expect(source.ranges).toEqual([
      { start: 0n, end: BigInt(VIDEO_EDGE_METADATA_BYTES) },
    ])
  })

  it.each([
    ['short head read', base, 0, -1],
    ['over-long head read', base, 0, 1],
    ['short gap read', makeHeadMoovMp4(1 << 20, 300 * 1024 - moovSize), 1, -1],
  ] as const)('rejects %s instead of zero-filling or overflowing', async (_label, bytes, corruptCall, delta) => {
    let calls = 0
    const faultySource: PreviewRangeSource = {
      exactSize: BigInt(bytes.byteLength),
      async read(range) {
        const current = calls++
        const slice = bytes.slice(Number(range.start), Number(range.end))
        if (current !== corruptCall) return slice
        if (delta < 0) return slice.slice(0, Math.max(0, slice.byteLength + delta))
        const extended = new Uint8Array(slice.byteLength + delta)
        extended.set(slice)
        return extended
      },
    }
    await expect(Mp4RangePreview.open(faultySource, new AbortController().signal))
      .rejects.toThrow(new VideoPreviewError('MP4 metadata range was not read exactly'))
  })
})

describe('v2 MP4 signed composition offsets and sample durations', () => {
  function withSignedOffset(name: string, entry: number, offset: number): Uint8Array<ArrayBuffer> {
    const bytes = fixture(name)
    const ctts = findBox(bytes, 'ctts')
    expect(ctts).toBeGreaterThanOrEqual(0)
    const view = new DataView(bytes.buffer)
    view.setUint8(ctts + 8, 1)
    // Each ctts v1 run contains a 32-bit count followed by a signed 32-bit offset.
    view.setInt32(ctts + 16 + entry * 8 + 4, offset, false)
    return bytes
  }

  it('keeps visible keyframes when a non-sync sample has a negative CTS', async () => {
    const bytes = withSignedOffset('h264-bframes-edit-list.mp4', 1, -2048)
    const preview = await Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal)

    expect(preview.metadata.durationSeconds).toBe(2)
    const seg0 = await preview.segmentAt(0, new AbortController().signal)
    expect(seg0.keyframeSeconds).toBe(0)
    expect(seg0.decodeSeconds).toBe(0)
    const samples0 = await segmentSamples(new Uint8Array(await seg0.bytes.arrayBuffer()))
    expect(samples0).toMatchObject([{ is_sync: true, dts: 0, cts: 0 }])

    const seg1 = await preview.segmentAt(1.5, new AbortController().signal)
    expect(seg1.keyframeSeconds).toBe(1)
  })

  it('excludes a negative-CTS pre-roll keyframe while keeping later visible keyframes', async () => {
    const bytes = withSignedOffset('h264-bframes-edit-list.mp4', 0, -1024)
    const preview = await Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal)
    expect((await preview.segmentAt(0, new AbortController().signal)).keyframeSeconds).toBe(1)
  })

  // Both pre-roll frames would land at 0.4 s inside the 0.5 s empty edit if
  // the delay were applied before checking the start of the media edit.
  it.each([
    { cts: -1024, mediaStart: 0, firstVisible: 1.7 },
    { cts: 1024, mediaStart: 2048, firstVisible: 1.5 },
  ])('excludes CTS $cts before media time $mediaStart despite a leading empty edit', async ({
    cts, mediaStart, firstVisible,
  }) => {
    const bytes = withSignedOffset('h264-leading-empty-edit.mp4', 0, cts)
    const elst = findBox(bytes, 'elst')
    expect(elst).toBeGreaterThanOrEqual(0)
    // elst v0: the second edit follows a 12-byte empty edit and starts with its duration.
    new DataView(bytes.buffer).setInt32(elst + 16 + 12 + 4, mediaStart, false)
    const source = new RecordedSource(bytes)
    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(source, signal)
    const visible = (await segmentSamples(bytes)).find(sample => sample.is_sync && sample.cts >= mediaStart)!
    for (const target of [0, 0.4, 0.5, 1, firstVisible]) {
      const segment = await preview.segmentAt(target, signal)
      expect(segment.keyframeSeconds).toBeCloseTo(firstVisible, 6)
      expect(source.ranges.at(-1)?.start).toBe(BigInt(visible.offset))
    }
  })

  // FFmpeg 8.1: `-f lavfi -i testsrc=size=64x64:rate=24 -t 1.5 -c:v libx264 -g 12 -bf 3
  // -x264-params open-gop=1:scenecut=0:b-adapt=0 -pix_fmt yuv420p`, then
  // `-ss 0.5 -i source.mp4 -c copy -movflags +faststart+negative_cts_offsets`.
  // mp4box derives the final duration from mdhd and the last DTS.
  it('seeks across an open-GOP cut with negative CTS and a zero-duration last sample', async () => {
    const bytes = fixture('h264-open-gop-signed-cts.mp4')
    const samples = await segmentSamples(bytes)
    expect(samples.some(sample => sample.cts < 0)).toBe(true)
    expect(samples.slice(0, -1).every(sample => sample.duration > 0)).toBe(true)
    expect(samples.at(-1)?.duration).toBe(0)

    const signal = new AbortController().signal
    const preview = await Mp4RangePreview.open(new RecordedSource(bytes), signal)
    for (const [target, expected] of [[0, 0], [0.4, 0], [0.5, 0.5], [1, 0.5]] as const) {
      const segment = await preview.segmentAt(target, signal)
      expect(segment.keyframeSeconds).toBe(expected)
      expect(segment.decodeSeconds).toBe(0)
    }
  })

  it('rejects zero-duration samples before the last sample', async () => {
    const bytes = fixture('h264-no-edit-list.mp4')
    const stts = findBox(bytes, 'stts')
    expect(stts).toBeGreaterThanOrEqual(0)
    // The single stts run covers the entire track, collapsing both keyframes to DTS 0.
    new DataView(bytes.buffer).setUint32(stts + 20, 0, false)

    await expect(Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal))
      .rejects.toThrow(new VideoPreviewError('MP4 sample timing exceeds the preview limits'))
  })

  it('rejects a crafted ctts v1 sample whose negative CTS exceeds the timing limit', async () => {
    // At timescale 10240 Hz, VIDEO_MAXIMUM_SECONDS (86400 s) is 884,736,000 ticks.
    // An int32 offset of -2,000,000,000 puts sample 1 well below -maximumTicks.
    const bytes = withSignedOffset('h264-bframes-edit-list.mp4', 1, -2_000_000_000)
    await expect(Mp4RangePreview.open(new RecordedSource(bytes), new AbortController().signal))
      .rejects.toThrow(new VideoPreviewError('MP4 sample timing exceeds the preview limits'))
  })
})
