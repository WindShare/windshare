import { useMemo, useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { Breakdown } from '../fleet/breakdown'
import { useMonitor } from '../fleet/use-monitor'
import { networkCopy } from '../locales'
import type { Activity, NodeDetails } from '../model'
import { TrendChart, type ChartSelection } from './chart'
import { NodeComparison } from './comparison'
import { trendFormat } from './format'
import type { HistoryRange, HistoryReport } from './model'
import { historySeries, liveSeries, SECONDS_PER_MINUTE, summarize, type Group, type Series, type Summary } from './series'
import { ServiceTable } from './services'
import { Incidents, SummaryStrip } from './summary'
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

interface BoardProps {
  selection?: ChartSelection
  series: Series
  summary: Summary
  selected: Group
  choose: (group: Group) => void
  children?: ReactNode
}

function Board({ series, summary, selected, choose, children, selection }: BoardProps) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  // Daily accounting can still supply recorded bytes when every heartbeat is missing.
  const relayOnly = selected === 'load' || (selected === 'bandwidth' && summary.values.recorded === undefined)
  return <>
    <SummaryStrip series={series} summary={summary} format={format} selected={selected} choose={choose} />
    {relayOnly && summary.coverage === 'none' ? <small role="status">{t.noRelaySamples}</small> : <div className="trend-detail">
      <TrendChart series={series} summary={summary} group={selected} format={format} {...selection}
        title={selected === 'service' && series.scope === 'node' ? t.relayIncidents : t.trendGroups[selected]} />
      <ScopeNote series={series} group={selected} gaps={summary.coverage === 'partial'} />
      {selected === 'service' && children}
    </div>}
  </>
}

function Historical({ api, range, node, group, choose, selection }: {
  api: AuthorityClient; range: HistoryRange; node?: string; group: Group; choose: (group: Group) => void
  selection?: ChartSelection
}) {
  const t = useCopy(networkCopy)
  const [report, setReport] = useState<HistoryReport>()
  const { error, refresh } = useMonitor({
    scope: node ?? 'fleet', receivedAt: null, watching: true,
    read: signal => api.history(range, node, signal), accept: setReport,
  })
  const series = useMemo(() => report && historySeries(report, range, node ? 'node' : 'fleet'), [report, range, node])
  if (!series || !report) return error ? <ReadError error={error} retry={refresh} />
    : <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>
  const summary = summarize(series)
  const empty = !series.points.some(point => point && Object.values(point.values).some(value => value !== undefined))
  return <>
    <ReadError error={error} retry={refresh} />
    {empty ? <small role="status">{t.historyEmpty}</small> : <>
      <Incidents summary={summary} range={t[range]} show={group === 'service' ? undefined : () => choose('service')} />
      <Board series={series} summary={summary} selected={group} choose={choose} selection={selection} />
    </>}
    {!node && range === 'days' && !report.daily_relay_usage && <small>{t.usageUnavailable}</small>}
  </>
}

function NodeHistory({ api, range, node, start, initialGroup = 'bandwidth' }: {
  api: AuthorityClient; range: HistoryRange; node: string; start?: number; initialGroup?: Group
}) {
  const [group, choose] = useState(initialGroup)
  return <Historical key={range} range={range} node={node} api={api} group={group} choose={choose} selection={{ initialStart: start }} />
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
    {range === 'live' ? <>
      <Incidents summary={summary} range={duration} show={group === 'service' ? undefined : () => setGroup('service')} />
      <Board series={series} summary={summary} selected={group} choose={setGroup}>
        <ServiceTable report={activity} time={duration} />
        <small>{t.activityScope} {t.serverErrorScope}</small>
      </Board>
    </> : <Historical key={range} range={range} api={api} group={group} choose={setGroup}
      selection={group === 'growth' ? undefined : {
        detail: (point, format, latest) => <NodeComparison api={api} range={range} group={group} nodes={nodes}
          point={point} format={format} latest={latest}>
          {(node, start) => <NodeHistory api={api} range={range} node={node} start={start} initialGroup={group} />}
        </NodeComparison>,
      }} />}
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
