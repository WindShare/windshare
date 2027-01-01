import { SECONDS_PER_DAY, SECONDS_PER_HOUR } from '../../duration.ts'
import { MIN_VISIBLE_BPS } from '../../fleet/egress.ts'
import { BITS_PER_MEGABIT } from '../../fleet/health.ts'
import type { Metric, Series } from '../series'

const MIN_RATE_SCALE_BPS = BITS_PER_MEGABIT
const BITS_PER_BYTE = 8

function axis(key: Metric) {
  if (key === 'average') return 'egress'
  if (key === 'recorded') return 'volume'
  return key
}

export function numericMaximum(key: Metric, peak: number) {
  // Control frames should not look like a busy link. A single error or
  // refusal, however, must remain visible even in an otherwise quiet window.
  return axis(key) === 'egress' ? Math.max(MIN_RATE_SCALE_BPS, peak) : peak
}

// Volumes need a lower floor than a full hour or day at 1 Mbps, or small
// transfers disappear. Round up in binary units to keep the byte axis readable.
function volumeMaximum(peak: bigint, range: Series['range']) {
  const seconds = range === 'days' ? SECONDS_PER_DAY : SECONDS_PER_HOUR
  const floor = MIN_VISIBLE_BPS * seconds / BITS_PER_BYTE
  let limit = 1n
  while (limit < floor || limit < peak) limit *= 2n
  return limit
}

export function chartScale({ range, points }: Series, rows: readonly Metric[]) {
  const maxima = new Map<Metric, number | bigint>()
  for (const key of rows) {
    const group = axis(key)
    for (const point of points) {
      const value = point?.values[key]
      const previous = maxima.get(group)
      if (value !== undefined && (previous === undefined || value > previous)) maxima.set(group, value)
    }
  }
  for (const [group, peak] of maxima) {
    const limit = typeof peak === 'bigint' ? volumeMaximum(peak, range) : numericMaximum(group, peak)
    maxima.set(group, limit)
  }

  return {
    rate: maxima.get('egress'),
    volume: maxima.get('volume'),
    fraction(key: Metric, value: number | bigint) {
      const maximum = maxima.get(axis(key))
      return maximum ? Number(value) / Number(maximum) : 0
    },
  }
}
