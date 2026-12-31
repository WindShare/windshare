import { useId, useMemo, useState, type PointerEvent, type ReactNode } from 'react'
import { Bytes } from '../../ui/layout'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { TrendFormat } from './format'
import { incomplete, metrics, samplesFor, type Group, type Metric, type Point, type Series, type Summary } from './series'
import { ServiceTable } from './services'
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
    const sources = group === 'growth' ? undefined : format.sources(point)
    const partial = group !== 'growth' && point.coverage && incomplete(point.coverage)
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
    return { start: point.start, api: point.api, time, sources, partial, bars, tick: format.tick(point), description: description.filter(Boolean).join(', ') }
  })
}

function Amount({ n, text }: { n?: number | bigint; text: string }) {
  if (n === undefined) return <span title={text}>—</span>
  return typeof n === 'bigint' ? <Bytes value={String(n)} /> : text
}

function Totals({ series, summary, group, format }: {
  series: Series; summary: Summary; group: Group; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const { values } = summary
  // Primary values stay in the group buttons. Nonzero incidents already have their own strip.
  const keys = metrics(series, group).filter(key => key === 'volume' || key === 'recorded' || key === 'high' || key === 'shares')
  if (!keys.length) return null
  return <div className="trend-totals">
    {keys.map(key => {
      const n = values[key]
      const { samples, expected } = samplesFor(series.points, key)
      return <span key={key}>
        {key === 'shares' ? t.peakShares : format.labels[key]} <strong>
          <Amount n={n} text={n === undefined ? t.noSample : format.value(key, n)} />
        </strong>
        {samples > 0 && samples < expected && <small>{t.samples(samples, expected)}</small>}
      </span>
    })}
  </div>
}

export interface ChartSelection {
  initialStart?: number
  detail?: (point: Point, format: TrendFormat, latest: boolean) => ReactNode
}

interface ChartProps extends ChartSelection {
  series: Series
  group: Group
  format: TrendFormat
  summary: Summary
  title: string
}

export function TrendChart({ series, group, format, summary, title, initialStart, detail }: ChartProps) {
  const t = useCopy(networkCopy)
  const radio = useId()
  const columns = useMemo(() => describe(series, group, format, t.noSample), [series, group, format, t.noSample])
  // Keep a selected UTC period stable as the window advances. The default follows the newest sample.
  const [pinned, pin] = useState<number | null>(initialStart ?? null)
  const [hovered, hover] = useState<number | null>(null)
  const latest = columns.length - 1
  const match = columns.findIndex(column => column?.start === pinned)
  const checked = match < 0 ? latest : match
  const current = hovered !== null && columns[hovered] ? hovered : checked
  const point = columns[current]
  const selected = series.points[checked]
  // A preview should never re-sort the pinned fleet or start another read.
  const comparison = useMemo(() => selected && detail?.(selected, format, checked === latest),
    [selected, detail, format, checked, latest])
  if (!point || !columns.some(column => column?.bars.some(bar => bar.n !== undefined))) {
    return <small role="status">{t.historyEmpty}</small>
  }

  function select(index: number) {
    pin(index === latest ? null : columns[index]?.start ?? null)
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
    else hover(index)
  }

  return <>
    <Totals series={series} summary={summary} format={format} group={group} />
    <div className="trend-chart" data-group={group} data-rows={point.bars.length}>
      <div className="trend-heading">
        <span>{format.interval}</span>
        {point.sources && <span className="trend-sources" data-gap={point.partial}>{point.sources}</span>}
        <strong>{point.time}</strong>
      </div>
      <div className="trend-labels">{point.bars.map(bar => <span key={bar.key}>{bar.label}</span>)}</div>
      <div className="trend-columns" role="radiogroup" aria-label={title + ' · ' + format.interval}
        onPointerMove={scrub} onPointerUp={scrub} onPointerLeave={() => hover(null)}>
        {columns.map((column, index) => column
          ? <label key={column.start} data-current={index === current} data-gap={column.partial} data-pinned={!!detail && index === checked}
            onPointerEnter={event => { if (event.pointerType === 'mouse') hover(index) }}>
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
    {comparison}
    {group === 'service' && point.api !== undefined && <ServiceTable report={point.api} time={point.time + ' UTC'} />}
  </>
}
