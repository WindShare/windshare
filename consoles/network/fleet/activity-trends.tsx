import { useId, useMemo, useState, type PointerEvent, type ReactNode } from 'react'
import type { Locale } from '../../ui/locale'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity, ActivityMinute } from '../model'
import { fleetRate } from './egress'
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

// The activity window covers the fleet even when the node list is paginated.
export type TrendSource = { kind: 'relay'; currentRelays: number | null } | { kind: 'service' }
type Metric = {
  key: string
  label: string
  read: (minute: ActivityMinute) => number | undefined
  format?: (value: number) => string
}

function metrics(kind: TrendSource['kind'], locale: Locale): Metric[] {
  const t = networkCopy[locale]
  if (kind === 'service') return [
    { key: 'requests', label: t.requests, read: m => m.requests },
    { key: 'server_errors', label: t.serverErrors, read: m => m.server_errors },
    { key: 'rate_limited', label: t.limited, read: m => m.rate_limited },
    { key: 'accounts_created', label: t.accountsCreated, read: m => m.accounts_created },
  ]
  return [
    { key: 'egress', label: t.zoneEgress, read: m => m.relay?.intervals?.egress_bps, format: bps => {
      const { value, unit } = fleetRate(bps, locale)
      return value + ' ' + unit
    } },
    { key: 'sessions', label: t.zoneSessions, read: m => m.relay?.active_sessions },
    { key: 'shares', label: t.residentShares, read: m => m.relay?.resident_shares },
    { key: 'refusals', label: t.admissionRefusals, read: m => m.relay?.intervals?.admission_refusals },
  ]
}

function relayCoverage(relay: ActivityMinute['relay'], current: number | null, locale: Locale) {
  if (!relay) return { sources: networkCopy[locale].noSample, partial: false }
  const reports = relay.reporting_relays
  const intervals = relay.intervals?.sampled_relays ?? 0
  return {
    sources: networkCopy[locale].relaySources(reports, intervals, current),
    partial: intervals < reports || (current !== null && reports < current),
  }
}

function describeMinutes(minutes: Activity['minutes'], kind: TrendSource['kind'], locale: Locale, currentRelays: number | null) {
  const t = networkCopy[locale]
  const time = new Intl.DateTimeFormat(locale, { timeStyle: 'medium', hourCycle: 'h23' })
  const ticks = new Intl.DateTimeFormat(locale, { timeStyle: 'short', hourCycle: 'h23' })
  const number = new Intl.NumberFormat(locale)
  // A single failure must stay visible even when request counts are orders of magnitude higher.
  const rows = metrics(kind, locale).map(metric => ({
    ...metric, peak: Math.max(...minutes.map(minute => minute ? metric.read(minute) ?? 0 : 0)),
  }))
  return minutes.map(minute => {
    if (!minute) return null
    const range = minuteRange(minute, time, t.partialMinute)
    const bars = rows.map(({ key, label, read, format = number.format, peak }) => {
      const value = read(minute)
      if (value === undefined) return { key, label, value: null, height: null }
      const height = value ? Math.max(MIN_BAR_PERCENT, 100 * value / peak) : 0
      return { key, label, value: format(value), height }
    })
    const coverage = kind === 'relay' ? relayCoverage(minute.relay, currentRelays, locale) : undefined
    const tick = ticks.format(minute.last_second * MILLIS_PER_SECOND)
    const values = bars.map(bar => bar.label + ' ' + (bar.value ?? t.noSample))
    return { range, tick, bars, ...coverage, description: [range, ...values, coverage?.sources].filter(Boolean).join(', ') }
  })
}

function TrendBar({ metric, height }: { metric: string; height: number | null }) {
  return <svg aria-hidden="true" data-metric={metric}>
    {height
      ? <rect y={100 - height + '%'} width="100%" height={height + '%'} rx="2" />
      : <line x2="100%" y1="100%" y2="100%" data-missing={height === null} />}
  </svg>
}

export function ActivityTrends(props: Pick<Activity, 'minutes'> & TrendSource) {
  const { minutes, kind } = props
  const currentRelays = kind === 'relay' ? props.currentRelays : null
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const columns = useMemo(() => describeMinutes(minutes, kind, locale, currentRelays), [minutes, kind, locale, currentRelays])
  const title = kind === 'relay' ? t.relayTrends : t.serviceActivity
  return <TrendGrid title={title} interval={t.perMinute} columns={columns} />
}

export interface TrendColumn {
  range: string
  tick?: string
  sources?: string
  partial?: boolean
  description: string
  bars: { key: string; label: string; value: ReactNode; height: number | null }[]
}

export function TrendGrid({ columns, title, interval }: {
  columns: (TrendColumn | null)[]; title: string; interval: string
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const group = useId()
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
    <div className="trend-heading">
      <span>{interval}</span>
      {minute.sources !== undefined && <span className="trend-sources" data-gap={minute.partial}>{minute.sources}</span>}
      <span>{minute.range}</span>
    </div>
    <div className="trend-labels">{minute.bars.map(bar => <span key={bar.key}>{bar.label}</span>)}</div>
    <div className="trend-columns" role="radiogroup" aria-label={title + ' · ' + interval}
      onPointerMove={scrub} onPointerLeave={() => setHovered(null)}>
      {columns.map((column, index) => column
        ? <label key={index} data-current={index === current} data-gap={column.partial}
          onPointerEnter={event => { if (event.pointerType === 'mouse') setHovered(index) }}>
          <input type="radio" name={group} className="sr-only" aria-label={column.description}
            checked={index === checked} onChange={() => { setSelected(index); setHovered(null) }} />
          {column.bars.map(({ key, height }) =>
            <TrendBar key={key} metric={key} height={height} />)}
        </label>
        : <span key={index} className="trend-missing" title={t.beforeStart} onPointerEnter={() => setHovered(null)} />)}
    </div>
    <div className="trend-values">{minute.bars.map(bar =>
      <strong key={bar.key} data-errors={bar.key === 'server_errors' && !!bar.height}
        data-refusals={bar.key === 'refusals' && !!bar.height}>{bar.value ?? '—'}</strong>)}</div>
    {minute.tick && <div className="trend-ticks" aria-hidden="true">
      <span>{columns[0]?.tick}</span><span>{columns[Math.floor(latest / 2)]?.tick}</span><span>{columns[latest]?.tick}</span>
    </div>}
  </div>
}
