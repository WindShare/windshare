import type { previewSamples } from '../sampling'
import { numericMaximum } from './scale'

const STRIDE = 5
const HEIGHT = 24
const MIN_POSITIVE_HEIGHT = 3
const ZERO_HEIGHT = 1.5

export function Sparkline({ preview }: { preview: ReturnType<typeof previewSamples> }) {
  if (preview.kind !== 'sampled') return null
  const { samples, metric, peak } = preview
  const maximum = numericMaximum(metric, peak)
  return <svg className="sparkline" aria-hidden="true" viewBox={`0 0 ${samples.length * STRIDE} ${HEIGHT}`} preserveAspectRatio="none">
    {samples.map((sample, index) => {
      // Empty slots keep their place. A measured zero still has a baseline.
      if (!sample) return null
      const height = sample.value ? Math.max(MIN_POSITIVE_HEIGHT, HEIGHT * sample.value / maximum) : ZERO_HEIGHT
      return <rect key={index} x={index * STRIDE} width={STRIDE - 1} y={HEIGHT - height} height={height} rx="1"
        data-gap={sample.partial} />
    })}
  </svg>
}
