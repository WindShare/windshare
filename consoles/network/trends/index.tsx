import { useMemo, useRef, useState } from 'react'
import { Icon } from '../../ui/Icon'
import { ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { SECONDS_PER_MINUTE } from '../duration'
import { Breakdown } from '../fleet/breakdown'
import { useMonitor } from '../fleet/use-monitor'
import { networkCopy } from '../locales'
import type { Activity, NodeDetails } from '../model'
import { TrendChart } from './chart'
import { NodeComparison, type ComparisonState } from './comparison'
import { trendFormat, type TrendFormat } from './format'
import type { Highlight } from './highlights'
import type { HistoryRange, HistoryReport } from './model'
import { historySeries, liveSeries, metrics, selectedIndex, summarize,
  type Group, type Point, type Series, type Summary } from './series'
import { ListenerCounts, ServiceTable } from './services'
import { HistoryHighlights, LiveIncidents, SummaryStrip } from './summary'
import './trends.css'

type Range = Series['range']

function Ranges<R extends Range>({ options, range, select, liveLabel }: {
  options: readonly R[]; range: R; select: (next: R) => void; liveLabel?: string
}) {
  const t = useCopy(networkCopy)
  const labels = { live: liveLabel, hours: t.hours, days: t.days }
  return <div className="trend-ranges" role="group" aria-label={t.trendRange}>
    {options.map(option => <button key={option} type="button" aria-pressed={range === option}
      onClick={() => select(option)}>{labels[option]}</button>)}
  </div>
}

function ScopeNote({ series, group, gaps }: { series: Series; group: Group; gaps: boolean }) {
  const t = useCopy(networkCopy)
  const live = series.range === 'live'
  const fleet = series.scope === 'fleet'
  const peakScope = fleet ? t.peakScope : t.nodeScope
  const notes = {
    bandwidth: live ? t.livePeakScope : peakScope,
    load: fleet ? [live ? t.liveLoadScope : t.fleetLoad, t.residentScope].join(' ') : t.nodeHighLoad,
    growth: series.range === 'days' ? t.relayUsageScope : '',
    service: fleet && !live ? [t.historicalApi, t.serverErrorScope, t.refusalTrend].join(' ') : t.refusalTrend,
  }
  const legend = gaps && group !== 'growth' && t.historyLegend
  return (notes[group] || legend) && <small>{notes[group]} {legend}</small>
}

type HistoryView = { api: AuthorityClient; range: HistoryRange } & (
  | { kind: 'fleet'; nodes: NodeDetails[] }
  | { kind: 'node'; node: string; start?: number }
)

function PeriodDetails({ view, point, format, group, latest, comparison, change }: {
  view: HistoryView; point: Point; format: TrendFormat; group: Group; latest: boolean
  comparison: ComparisonState; change: (state: ComparisonState) => void
}) {
  const time = format.time(point) + ' UTC'
  return <>
    {group === 'service' && <ListenerCounts point={point} time={time} />}
    {view.kind === 'fleet' && <NodeComparison api={view.api} range={view.range} nodes={view.nodes}
      group={group} point={point} format={format} state={comparison} change={change} latest={latest}>
      {(node, start) => <NodeHistory api={view.api} range={view.range} node={node} start={start} initialGroup={group} />}
    </NodeComparison>}
    {group === 'service' && point.api !== undefined && <ServiceTable report={point.api} time={time} />}
  </>
}

interface BoardProps {
  view: HistoryView | { kind: 'live'; activity: Activity; duration: string }
  series: Series
  summary: Summary
  selected: Group
  choose: (group: Group) => void
}

function Board({ series, summary, selected, choose, view }: BoardProps) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  const [pinned, pin] = useState(view.kind === 'node' ? view.start : undefined)
  const [comparison, setComparison] = useState<ComparisonState>({ kind: 'collapsed' })
  const details = useRef<HTMLDivElement>(null)
  const checked = selectedIndex(series.points, pinned)
  const point = series.points[checked]
  // Falling back to the newest period must not turn an expired peak into a live comparison.
  if (comparison.kind === 'highlight' && pinned !== undefined && point?.start !== pinned) {
    setComparison({ kind: 'collapsed' })
  }
  const service = selected === 'service'
  const hasData = metrics(series, selected).some(key => series.points.some(row => row?.values[key] !== undefined))

  function selectGroup(group: Group) {
    // A manually opened table follows the operator. A shortcut's ranking
    // belongs to its chart and would obscure unrelated service details.
    if (group !== selected && comparison.kind === 'highlight') setComparison({ kind: 'collapsed' })
    choose(group)
  }

  function jump({ group, peak, sort }: Highlight) {
    choose(group)
    pin(peak.start)
    setComparison(sort ? { kind: 'highlight', sort } : { kind: 'collapsed' })
    // A shortcut can change the chart height and reveal content below the fold.
    requestAnimationFrame(() => {
      const target = details.current
      if (!target) return
      target.focus({ preventScroll: true })
      if (target.getBoundingClientRect().bottom > window.innerHeight) target.scrollIntoView({ block: 'start' })
    })
  }

  // Daily accounting can still supply recorded bytes when every heartbeat is missing.
  const relayOnly = selected === 'load' || (selected === 'bandwidth' && summary.values.recorded === undefined)
  const empty = relayOnly && summary.coverage === 'none' ? t.noRelaySamples : t.historyEmpty
  return <>
    {view.kind === 'live'
      ? <LiveIncidents summary={summary} range={view.duration} show={service ? undefined : () => choose('service')} />
      : <HistoryHighlights series={series} summary={summary} format={format} jump={jump} />}
    <SummaryStrip series={series} summary={summary} format={format} selected={selected} choose={selectGroup} />
    {!hasData || !point ? <small role="status">{empty}</small> : <div className="trend-detail" ref={details} tabIndex={-1}>
      <TrendChart series={series} summary={summary} group={selected} format={format} checked={checked} pin={pin}
        title={service && series.scope === 'node' ? t.relayIncidents : t.trendGroups[selected]} />
      {view.kind !== 'live' && selected !== 'growth' && <PeriodDetails view={view} point={point} format={format}
        group={selected} comparison={comparison} change={setComparison} latest={checked === series.points.length - 1} />}
      <ScopeNote series={series} group={selected} gaps={summary.coverage === 'partial'} />
      {service && view.kind === 'live' && <>
        <ServiceTable report={view.activity} time={view.duration} />
        <small>{t.activityScope} {t.serverErrorScope}</small>
      </>}
    </div>}
  </>
}

function Historical({ view, group, choose }: {
  view: HistoryView; group: Group; choose: (group: Group) => void
}) {
  const t = useCopy(networkCopy)
  const { api, range, kind } = view
  const node = kind === 'node' ? view.node : undefined
  const [report, setReport] = useState<HistoryReport>()
  const { error, refresh } = useMonitor({
    scope: node ?? 'fleet', receivedAt: null, watching: true,
    read: signal => api.history(range, node, signal), accept: setReport,
  })
  const series = useMemo(() => report && historySeries(report, range, kind), [report, range, kind])
  if (!series || !report) return error ? <ReadError error={error} retry={refresh} />
    : <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>
  const summary = summarize(series)
  const empty = !series.points.some(point => point && Object.values(point.values).some(value => value !== undefined))
  return <>
    <ReadError error={error} retry={refresh} />
    {empty ? <small role="status">{t.historyEmpty}</small> :
      <Board series={series} summary={summary} selected={group} choose={choose} view={view} />}
    {!node && range === 'days' && !report.daily_relay_usage && <small>{t.usageUnavailable}</small>}
  </>
}

function NodeHistory({ api, range, node, start, initialGroup = 'bandwidth' }: {
  api: AuthorityClient; range: HistoryRange; node: string; start?: number; initialGroup?: Group
}) {
  const [group, choose] = useState(initialGroup)
  return <Historical key={range} group={group} choose={choose} view={{ kind: 'node', api, range, node, start }} />
}

export function FleetTrends({ api, activity, nodes, currentRelays }: {
  api: AuthorityClient; activity: Activity; nodes: NodeDetails[]; currentRelays: number | null
}) {
  const t = useCopy(networkCopy)
  const [range, setRange] = useState<Range>('live')
  const [group, setGroup] = useState<Group>('bandwidth')
  const series = useMemo(() => liveSeries(activity, currentRelays), [activity, currentRelays])
  const summary = useMemo(() => summarize(series), [series])
  const { covered_seconds, window_seconds } = activity
  const starting = covered_seconds < window_seconds
  const duration = starting ? t.sinceStart(Math.floor(covered_seconds / SECONDS_PER_MINUTE), covered_seconds % SECONDS_PER_MINUTE)
    : t.activityWindow(window_seconds / SECONDS_PER_MINUTE)

  return <section className="panel fleet-breakdown trends" aria-label={t.networkTrends}>
    <div className="trend-toolbar">
      <h2>{t.networkTrends}</h2>
      {range === 'live' && starting && <small>{duration}</small>}
      <Ranges options={['live', 'hours', 'days']} range={range} select={setRange}
        liveLabel={t.activityWindow(window_seconds / SECONDS_PER_MINUTE)} />
    </div>
    {range === 'live'
      ? <Board series={series} summary={summary} selected={group} choose={setGroup} view={{ kind: 'live', activity, duration }} />
      : <Historical key={range} group={group} choose={setGroup} view={{ kind: 'fleet', api, range, nodes }} />}
  </section>
}

export function NodeTrends({ api, node }: { api: AuthorityClient; node: string }) {
  const t = useCopy(networkCopy)
  const [range, setRange] = useState<HistoryRange>('hours')
  return <Breakdown className="node-trends" title={t.history} coverage={t.hours + ' · ' + t.days} summary={null}>
    <Ranges options={['hours', 'days']} range={range} select={setRange} />
    <NodeHistory range={range} node={node} api={api} />
  </Breakdown>
}
