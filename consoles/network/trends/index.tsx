import { useLayoutEffect, useMemo, useRef } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { SECONDS_PER_MINUTE } from '../duration'
import { Breakdown } from '../fleet/breakdown'
import { networkCopy } from '../locales'
import type { NodeDetails } from '../model'
import { TrendChart, TrendTotals } from './chart'
import { NodeComparison, type ComparisonState } from './comparison'
import { activityDuration, trendFormat, type TrendFormat } from './format'
import type { Activity, HistoryRange } from './model'
import { useTrendRange, useTrendSelection, type FleetTrendNavigation, type TrendSelection } from './selection'
import { liveSeries, metrics, partialGroup, selectedIndex, summarize,
  type Group, type Point, type Series, type Summary } from './series'
import { HistoricalRequests, ListenerCounts, ServiceTable } from './services'
import { HistoryHighlights, LiveIncidents, SummaryStrip } from './summary'
import { useHistory, type HistoryResource } from './use-history'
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
  const legend = gaps && t.historyLegend
  return (notes[group] || legend) && <small>{notes[group]} {legend}</small>
}

type HistoryView = { api: AuthorityClient; range: HistoryRange } & (
  | { kind: 'fleet'; nodes: NodeDetails[] }
  | { kind: 'node'; node: string }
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
  </>
}

interface BoardProps {
  view: HistoryView | { kind: 'live'; activity: Activity; duration: string }
  series: Series
  summary: Summary
  board: TrendSelection
}

function Board({ series, summary, board, view }: BoardProps) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  const { group: selected, start: pinned, choose } = board
  const checked = selectedIndex(series.points, pinned)
  const point = series.points[checked]
  const details = useRef<HTMLDivElement>(null)
  const sourceRow = useRef<HTMLTableRowElement>(null)
  useLayoutEffect(() => { board.reveal(sourceRow.current ?? details.current) }, [board, point])
  // Falling back to the newest period must not turn an expired peak into a live comparison.
  const expired = board.comparison.kind === 'highlight' && pinned !== undefined && point?.start !== pinned
  const comparison: ComparisonState = expired ? { kind: 'collapsed' } : board.comparison
  const service = selected === 'service'
  // A whole fleet can fall silent. A dash still needs a selectable period
  // so the operator can inspect the expected relays without any gauge values.
  const gaps = series.points.some(row => row && partialGroup(row, selected))
  const hasData = (view.kind !== 'live' && gaps)
    || metrics(series, selected).some(key => series.points.some(row => row?.values[key] !== undefined))

  // Daily accounting can still supply recorded bytes when every heartbeat is missing.
  const relayOnly = selected === 'load' || (selected === 'bandwidth' && summary.values.recorded === undefined)
  const empty = relayOnly && summary.coverage === 'none' ? t.noRelaySamples : t.historyEmpty
  return <>
    {view.kind === 'live' &&
      <LiveIncidents summary={summary} activity={view.activity} range={view.duration} show={service ? undefined : () => choose('service')} />}
    <SummaryStrip series={series} summary={summary} format={format} selected={selected} choose={choose} />
    {hasData && point && <TrendTotals series={series} summary={summary} group={selected} format={format} />}
    {!hasData || !point ? <small role="status">{empty}</small> : <div className="trend-detail" ref={details} tabIndex={-1}>
      {service && view.kind === 'fleet' && summary.api && <HistoricalRequests api={summary.api} range={view.range}
        format={format} inspect={board.inspectSource} />}
      <TrendChart series={series} group={selected} format={format} checked={checked} pin={start => board.pin(start, comparison)}
        title={service && series.scope === 'node' ? t.relayIncidents : t.trendGroups[selected]} />
      {view.kind !== 'live' && selected !== 'growth' && <PeriodDetails view={view} point={point} format={format}
        group={selected} comparison={comparison} change={board.compare} latest={checked === series.points.length - 1} />}
      {service && view.kind === 'fleet' && point.api !== undefined &&
        <ServiceTable report={point.api} time={format.time(point) + ' UTC'} ref={sourceRow}
          selected={point.start === pinned ? board.apiSource : undefined} />}
      <ScopeNote series={series} group={selected} gaps={gaps} />
      {service && view.kind === 'live' && <>
        <ServiceTable report={view.activity} time={view.duration} />
        <small>{t.activityScope} {t.serverErrorScope}</small>
      </>}
    </div>}
  </>
}

function HistoryBoard({ view, board, history }: { view: HistoryView; board: TrendSelection; history: HistoryResource }) {
  const t = useCopy(networkCopy)
  const { data, error } = history
  if (!data) return error ? null : <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>
  const { series, summary, empty, usageUnavailable } = data
  return <>
    {empty ? <small role="status">{t.historyEmpty}</small> :
      <Board series={series} summary={summary} board={board} view={view} />}
    {usageUnavailable && <small>{t.usageUnavailable}</small>}
  </>
}

function Historical({ view, board }: { view: HistoryView; board: TrendSelection }) {
  const history = useHistory(view)
  return <>
    <ReadError error={history.error} retry={history.refresh} />
    {history.data && <HistoryHighlights data={history.data} jump={board.jump} />}
    <HistoryBoard view={view} board={board} history={history} />
  </>
}

function NodeHistory({ api, range, node, start, initialGroup }: {
  api: AuthorityClient; range: HistoryRange; node: string; start: number; initialGroup: Group
}) {
  const board = useTrendSelection(initialGroup, start)
  return <Historical board={board} view={{ kind: 'node', api, range, node }} />
}

export function FleetTrends({ api, activity, nodes, currentRelays, trends, hourly }: {
  api: AuthorityClient; activity: Activity; nodes: NodeDetails[]; currentRelays: number | null
  trends: FleetTrendNavigation
  hourly: HistoryResource
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { range, setRange, board } = trends
  const series = useMemo(() => liveSeries(activity, currentRelays), [activity, currentRelays])
  const summary = useMemo(() => summarize(series), [series])
  const { covered_seconds, window_seconds } = activity
  const starting = covered_seconds < window_seconds
  const duration = activityDuration(activity, locale)

  const view = { kind: 'fleet' as const, api, nodes }
  return <section className="panel fleet-breakdown trends" aria-label={t.networkTrends}>
    <div className="trend-toolbar">
      <h2>{t.networkTrends}</h2>
      {range === 'live' && starting && <small>{duration}</small>}
      <Ranges options={['live', 'hours', 'days']} range={range} select={setRange}
        liveLabel={t.activityWindow(window_seconds / SECONDS_PER_MINUTE)} />
    </div>
    {range === 'live' && <Board series={series} summary={summary} board={board} view={{ kind: 'live', activity, duration }} />}
    {range === 'hours' && <>
      {hourly.error && <small className="trend-coverage" data-gap="true">
        {hourly.data ? <>{t.lastHistory} <DateStamp millis={hourly.data.receivedAt} /></> : t.historyUnavailable}
      </small>}
      <HistoryBoard board={board} view={{ ...view, range }} history={hourly} />
    </>}
    {range === 'days' && <Historical board={board} view={{ ...view, range }} />}
  </section>
}

export function NodeTrends({ api, node }: { api: AuthorityClient; node: string }) {
  const t = useCopy(networkCopy)
  const { range, setRange, board } = useTrendRange<HistoryRange>('hours')
  return <Breakdown className="node-trends" title={t.history} coverage={t.hours + ' · ' + t.days} summary={null}>
    <Ranges options={['hours', 'days']} range={range} select={setRange} />
    <Historical key={range} board={board} view={{ kind: 'node', api, range, node }} />
  </Breakdown>
}
