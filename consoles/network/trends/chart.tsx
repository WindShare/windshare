import { useId, useMemo, useState, type PointerEvent } from 'react'
import { Bytes } from '../../ui/layout'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { TrendFormat } from './format'
import { metrics, partialGroup, samplesFor, type Group, type Metric, type Series, type Summary } from './series'
import './chart.css'

const MIN_BAR_PERCENT = 5
const pairedScale = { average: 'egress', recorded: 'volume' } as const

function scale(key: Metric) {
  return key === 'average' || key === 'recorded' ? pairedScale[key] : key
}

function describe(series: Series, group: Group, format: TrendFormat, missing: string) {
  const rows = metrics(series, group)
  // Compare paired rates and volumes directly. Independent scales keep rare errors visible.
  const maxima = new Map<Metric, number>()
  for (const key of rows) {
    const peak = Math.max(...series.points.map(point => Number(point?.values[key] ?? 0)))
    maxima.set(scale(key), Math.max(maxima.get(scale(key)) ?? 0, peak))
  }
  return series.points.map(point => {
    if (!point) return null
    const sources = format.detail(point, group)
    const partial = partialGroup(point, group)
    const time = format.time(point)
    const description = [time, sources]
    const bars = rows.map(key => {
      const label = key === 'egress' && point.nodePeak ? format.peakLabels[point.nodePeak.window] : format.labels[key]
      const n = point.values[key]
      const text = n === undefined ? missing : format.value(key, n, point.nodePeak?.capacityMbps)
      description.push(label + ' ' + text)
      const height = n ? Math.max(MIN_BAR_PERCENT, 100 * Number(n) / (maxima.get(scale(key)) ?? 1)) : 0
      return { key, label, height, n, text }
    })
    return { start: point.start, time, sources, partial, bars, tick: format.tick(point), description: description.filter(Boolean).join(', ') }
  })
}

function Amount({ n, text }: { n?: number | bigint; text: string }) {
  if (n === undefined) return <span title={text}>—</span>
  return typeof n === 'bigint' ? <Bytes value={String(n)} /> : text
}

export function TrendTotals({ series, summary, group, format }: {
  series: Series; summary: Summary; group: Group; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const { values } = summary
  const labels = { ...format.labels, shares: t.peakShares, high: series.scope === 'fleet' ? t.fleetHighTotal : t.nodeHighTotal }
  // Primary values stay in the group buttons. Nonzero incidents already have their own strip.
  const keys = metrics(series, group).filter(key => key === 'volume' || key === 'recorded' || key === 'high' || key === 'shares')
  if (!keys.length) return null
  return <div className="trend-totals">
    {series.range !== 'live' && <span>{t[series.range]}</span>}
    {keys.map(key => {
      const n = values[key]
      const { samples, expected } = samplesFor(series.points, key)
      return <span key={key}>
        {labels[key]} <strong>
          <Amount n={n} text={n === undefined ? t.noSample : format.value(key, n)} />
        </strong>
        {samples > 0 && samples < expected && <small>{t.samples(samples, expected)}</small>}
      </span>
    })}
  </div>
}

interface ChartProps {
  checked: number | undefined
  pin: (start: number) => void
  series: Series
  group: Group
  format: TrendFormat
  title: string
}

export function TrendChart({ series, group, format, title, checked, pin }: ChartProps) {
  const t = useCopy(networkCopy)
  const radio = useId()
  const columns = useMemo(() => describe(series, group, format, t.noSample), [series, group, format, t.noSample])
  // Scrubbing previews the bars only. All tables read the board's selected period.
  const [hovered, hover] = useState<number | null>(null)
  const latest = columns.length - 1
  const preview = hovered === null ? -1 : columns.findIndex(column => column?.start === hovered)
  const current = preview < 0 ? checked ?? latest : preview
  const point = columns[current]
  const liveService = series.range === 'live' && group === 'service'
  const pinVisible = series.range !== 'live' || liveService
  const snapshot = liveService && checked !== undefined ? series.points[latest]?.end : undefined
  if (!point) {
    return <small role="status">{t.historyEmpty}</small>
  }

  function select(index: number) {
    const column = columns[index]
    if (column) pin(column.start)
    hover(null)
  }
  function scrub(event: PointerEvent<HTMLDivElement>) {
    if (event.pointerType !== 'touch') return
    const strip = event.currentTarget
    if (event.type === 'pointermove') strip.setPointerCapture(event.pointerId)
    const { left, width } = strip.getBoundingClientRect()
    const index = Math.floor((event.clientX - left) / width * columns.length)
    if (!columns[index]) return
    if (event.type === 'pointerup') select(index)
    else hover(columns[index].start)
  }

  return <>
    <div className="trend-chart" data-group={group} data-rows={point.bars.length}>
      <div className="trend-heading">
        <span>{format.interval}{snapshot !== undefined && ' · ' + format.snapshot(snapshot)}</span>
        {point.sources && <span className="trend-sources" data-gap={point.partial}>{point.sources}</span>}
        <strong>{pinVisible && preview >= 0 && current !== checked && t.preview + ' · '}{point.time}</strong>
      </div>
      <div className="trend-labels">{point.bars.map(bar => <span key={bar.key}>{bar.label}</span>)}</div>
      <div className="trend-columns" role="radiogroup" aria-label={title + ' · ' + format.interval}
        onPointerMove={scrub} onPointerUp={scrub} onPointerLeave={() => hover(null)} onPointerCancel={() => hover(null)}>
        {columns.map((column, index) => column
          ? <label key={column.start} data-current={index === current} data-gap={column.partial} data-pinned={pinVisible && index === checked}
            onPointerMove={event => { if (event.pointerType === 'mouse') hover(column.start) }}>
            <input type="radio" name={radio} className="sr-only" aria-label={column.description}
              checked={index === checked} onChange={() => select(index)} />
            {column.bars.map(({ key, n, height }) => <svg key={key} aria-hidden="true" data-metric={key}>
              {height ? <rect y={100 - height + '%'} width="100%" height={height + '%'} rx="2" />
                : <line x2="100%" y1="100%" y2="100%" data-missing={n === undefined} />}
            </svg>)}
          </label>
          : <span key={'missing' + index} className="trend-missing" title={t.beforeStart} onPointerEnter={() => hover(null)} />)}
      </div>
      <div className="trend-values">{point.bars.map(({ key, n, text }) =>
        <strong key={key} data-metric={key} data-positive={!!n}><Amount n={n} text={text} /></strong>)}</div>
      <div className="trend-ticks" aria-hidden="true">
        <span>{columns[0]?.tick}</span><span>{columns[Math.floor(latest / 2)]?.tick}</span><span>{columns[latest]?.tick}</span>
      </div>
    </div>
  </>
}
