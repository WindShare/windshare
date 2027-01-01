import { expect, test } from '@playwright/test'
import { presentSegments } from './media-preview-edit-list-probe'

// Browser media pipelines disagree about nonzero fragment origins. Every
// independent segment must present at zero while retaining the selected
// keyframe's source position; a stalled decoder fails through the
// production deadline instead of loading forever. Commands are in
// test/preview/mp4-range.test.ts.
const CASES = [
  // `-itsoffset 0.5 -bf 0`: keyframes at 0.5 s and 1.5 s, raw cts 0 and 1 s.
  { fixture: 'h264-leading-empty-edit-no-bframes.mp4', targets: [0, 1.5], keyframes: [0.5, 1.5] },
  // `-bf 0` copied with `-ss 0.5 -c copy`: keyframes at 0.5 s and 1.5 s.
  { fixture: 'h264-head-trimmed-no-bframes.mp4', targets: [0, 1.5], keyframes: [0.5, 1.5] },
  // `-bf 2`: a 0.2 s B-frame shift in the edit list.
  { fixture: 'h264-bframes-edit-list.mp4', targets: [0, 1.5], keyframes: [0, 1] },
  // Open-GOP stream copy with negative composition times and a zero-duration tail.
  { fixture: 'h264-open-gop-signed-cts.mp4', targets: [0, 0.5, 1], keyframes: [0, 0.5, 0.5] },
] as const

for (const { fixture, targets, keyframes } of CASES) {
  test(`preserves the keyframe timeline and reports frame presentation for ${fixture}`, async ({ page, browserName }) => {
    const results = await presentSegments(page, fixture, targets)
    // Windows WebKit can advertise H.264 without exposing either compositor callback.
    // Only that runtime may reject presentation; a decoder timeout must still fail.
    const missingCallbacks = browserName === 'webkit' && process.platform === 'win32' && await page.evaluate(() =>
      !('requestVideoFrameCallback' in HTMLVideoElement.prototype) &&
      !('cancelVideoFrameCallback' in HTMLVideoElement.prototype))
    expect(results).toHaveLength(targets.length)
    for (const [index, observation] of results.entries()) {
      const context = JSON.stringify(observation)
      expect(observation.outcome, context).toBe(missingCallbacks ? 'rejected-before-load' : 'presented')
      expect(observation.keyframeSeconds, context).toBeCloseTo(keyframes[index] ?? Number.NaN, 6)
      expect(observation.decodeSeconds, context).toBe(0)
      expect(observation.mediaTime, context).toBe(missingCallbacks ? null : 0)
    }
  })
}
