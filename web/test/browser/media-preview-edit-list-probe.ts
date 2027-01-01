import type { Page } from '@playwright/test'
import { BROWSER_CONTRACT_HOST_PATH } from './contract-host'

const FIXTURE_DIRECTORY = '/test/fixtures/preview'
// Longer than the production observer's own presentation deadline, so a stalled
// decoder reports 'failed' from production code before the harness gives up.
const HARNESS_TIMEOUT_MS = 15_000

export interface FrameObservation {
  readonly target: number
  readonly outcome: 'presented' | 'rejected-before-load' | 'failed' | 'timeout'
  readonly keyframeSeconds: number
  readonly decodeSeconds: number
  readonly mediaTime: number | null
  readonly currentTime: number
}

// Runs production segmentAt and observeVideoFrame against a real <video> for
// each target. Only the frame callback is wrapped, to read the mediaTime of the
// frame the observer accepted.
export async function presentSegments(
  page: Page,
  fixture: string,
  targets: readonly number[],
): Promise<FrameObservation[]> {
  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  return page.evaluate(async ({ fixturePath, targets, timeoutMs }) => {
    const mp4RangePath = '/src/preview/mp4-range.ts'
    const presentationPath = '/src/ui/share-content/video-frame-presentation.ts'
    const [mp4RangeModule, presentationModule] = await Promise.all([
      import(mp4RangePath) as Promise<typeof import('../../src/preview/mp4-range')>,
      import(presentationPath) as Promise<typeof import('../../src/ui/share-content/video-frame-presentation')>,
    ])

    const response = await fetch(fixturePath)
    if (!response.ok) throw new Error(`Fixture returned HTTP ${response.status}`)
    const bytes = new Uint8Array(await response.arrayBuffer())
    const source = {
      exactSize: BigInt(bytes.byteLength),
      async read(range: { readonly start: bigint; readonly end: bigint }, signal: AbortSignal) {
        signal.throwIfAborted()
        return bytes.slice(Number(range.start), Number(range.end))
      },
    }
    const signal = new AbortController().signal
    const preview = await mp4RangeModule.Mp4RangePreview.open(source, signal)

    const observations = []
    for (const target of targets) {
      const segment = await preview.segmentAt(target, signal)
      const url = URL.createObjectURL(segment.bytes)
      const video = document.createElement('video')
      video.muted = true
      video.playsInline = true
      video.preload = 'auto'
      video.hidden = true
      let lastMediaTime: number | undefined
      // Preserve missing APIs so the observer sees exactly the native decoder's capabilities.
      const request = video.requestVideoFrameCallback
      if (typeof request === 'function') {
        video.requestVideoFrameCallback = callback => request.call(video, (now, metadata) => {
          lastMediaTime = metadata.mediaTime
          callback(now, metadata)
        })
      }
      const outcome = await new Promise<FrameObservation['outcome']>((resolve) => {
        let close = () => {}
        const timer = setTimeout(() => { close(); resolve('timeout') }, timeoutMs)
        close = presentationModule.observeVideoFrame(
          video,
          segment.decodeSeconds,
          () => { clearTimeout(timer); resolve('presented') },
          () => {
            clearTimeout(timer)
            // A decode error or the observer's deadline cannot prove rejection of a missing API.
            resolve(video.hasAttribute('src') ? 'failed' : 'rejected-before-load')
          },
        )
        document.body.append(video)
        video.src = url
      })
      observations.push({
        target,
        outcome,
        keyframeSeconds: segment.keyframeSeconds,
        decodeSeconds: segment.decodeSeconds,
        mediaTime: lastMediaTime ?? null,
        currentTime: video.currentTime,
      })
      video.removeAttribute('src')
      video.load()
      video.remove()
      URL.revokeObjectURL(url)
    }
    return observations
  }, { fixturePath: `${FIXTURE_DIRECTORY}/${fixture}`, targets, timeoutMs: HARNESS_TIMEOUT_MS })
}
