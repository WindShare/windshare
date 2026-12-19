import { useId, useMemo, useState, type PointerEvent } from 'react'
import type { Locale } from '../../ui/locale'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity, ActivityMinute } from '../model'
import './activity-trends.css'

const SECONDS_PER_MINUTE = 60
const MILLIS_PER_SECOND = 1000
const MIN_BAR_PERCENT = 12

function minuteRange(minute: ActivityMinute, time: Intl.DateTimeFormat, partial: string) {
  const { first_second, last_second } = minute
  const start = time.format(first_second * MILLIS_PER_SECOND)
  const end = time.format(last_second * MILLIS_PER_SECOND)
  const range = first_second === last_second ? start : start + ' – ' + end
  return last_second - first_second + 1 < SECONDS_PER_MINUTE ? range + ' · ' + partial : range
}

function describeMinutes(minutes: Activity['minutes'], locale: Locale) {
  const t = networkCopy[locale]
  const time = new Intl.DateTimeFormat(locale, { timeStyle: 'medium', hourCycle: 'h23' })
  const number = new Intl.NumberFormat(locale)
  const metrics = [
    ['requests', t.requests],
    ['server_errors', t.serverErrors],
    ['rate_limited', t.limited],
    ['accounts_created', t.accountsCreated],
  ] as const
  // A single failure must stay visible even when request counts are orders of magnitude higher.
  const rows = metrics.map(([key, label]) => ({
    key, label, peak: Math.max(...minutes.map(minute => minute?.[key] ?? 0)),
  }))
  return minutes.map(minute => {
    if (!minute) return null
    const range = minuteRange(minute, time, t.partialMinute)
    const bars = rows.map(({ key, label, peak }) => {
      const value = minute[key]
      const height = value ? Math.max(MIN_BAR_PERCENT, 100 * value / peak) : 0
      return { key, label, value: number.format(value), height }
    })
    return { range, bars, description: [range, ...bars.map(bar => bar.label + ' ' + bar.value)].join(', ') }
  })
}

export function ActivityTrends({ minutes }: Pick<Activity, 'minutes'>) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const group = useId()
  const columns = useMemo(() => describeMinutes(minutes, locale), [minutes, locale])
  const latest = columns.length - 1
  const [selected, setSelected] = useState(latest)
  const [hovered, setHovered] = useState<number | null>(null)
  const checked = columns[selected] ? selected : latest
  const current = hovered !== null && columns[hovered] ? hovered : checked
  const minute = columns[current]
  if (!minute) return null

  function scrub(event: PointerEvent<HTMLDivElement>) {
    if (event.pointerType !== 'touch') return
    const strip = event.currentTarget
    // On drag, keep the starting radio from handling a tap when the finger lifts.
    strip.setPointerCapture(event.pointerId)
    const { left, width } = strip.getBoundingClientRect()
    const index = Math.floor((event.clientX - left) / width * columns.length)
    if (columns[index]) setSelected(index)
  }

  return <div className="activity-trends">
    <div className="trend-heading"><span>{t.perMinute}</span><span>{minute.range}</span></div>
    <div className="trend-labels">{minute.bars.map(bar => <span key={bar.key}>{bar.label}</span>)}</div>
    <div className="trend-columns" role="radiogroup" aria-label={t.perMinute}
      onPointerMove={scrub} onPointerLeave={() => setHovered(null)}>
      {columns.map((column, index) => column
        ? <label key={index} data-current={index === current}
          onPointerEnter={event => { if (event.pointerType === 'mouse') setHovered(index) }}>
          <input type="radio" name={group} className="sr-only" aria-label={column.description}
            checked={index === checked} onChange={() => { setSelected(index); setHovered(null) }} />
          {column.bars.map(({ key, height }) =>
            <svg key={key} aria-hidden="true" data-metric={key}>
              {height > 0
                ? <rect y={100 - height + '%'} width="100%" height={height + '%'} rx="2" />
                : <line x2="100%" y1="100%" y2="100%" />}
            </svg>)}
        </label>
        : <span key={index} className="trend-missing" title={t.beforeStart} onPointerEnter={() => setHovered(null)} />)}
    </div>
    <div className="trend-values">{minute.bars.map(bar =>
      <strong key={bar.key} data-errors={bar.key === 'server_errors' && bar.height > 0}>{bar.value}</strong>)}</div>
  </div>
}
