import { useId, useLayoutEffect, useMemo, useRef, useState, type ReactNode, type Ref } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { SECONDS_PER_MINUTE } from '../duration'
import { Breakdown } from '../fleet/breakdown'
import { networkCopy } from '../locales'
import type { NodeDetails } from '../model'
import { nodeHref } from '../navigation/routes'
import type { ApiIssue } from './api-summary'
import { TrendChart, TrendTotals } from './chart'
import { GapContext, GapLinks } from './collection/gaps'
import { NodeComparison, type ComparisonState } from './comparison'
import { activityDuration, trendFormat, type TrendFormat } from './format'
import type { Activity, HistoryRange, HistoryTarget } from './model'
import { useTrendRange, useTrendSelection, type FleetTrendNavigation, type TrendSelection } from './selection'
import { metrics, partialGroup, summarize,
  type Group, type Point, type Series, type Summary } from './series'
import { ListenerCounts, RequestSummary, ServiceTable } from './services'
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
  const [selected, inspect] = useState<HistoryTarget>()
  const time = format.time(point) + ' UTC'
  return <>
    {group === 'service' && <ListenerCounts point={point} time={time} />}
    {view.kind === 'fleet' && <NodeComparison api={view.api} range={view.range} nodes={view.nodes}
      group={group} point={point} format={format} state={comparison} change={change} latest={latest} inspect={inspect} />}
    {selected && <NodeHistoryDialog api={view.api} range={view.range} relay={selected} initialGroup={group}
      close={() => inspect(undefined)} />}
  </>
}

interface BoardProps {
  view: HistoryView | { kind: 'live'; activity: Activity; duration: string }
  series: Series
  summary: Summary
  board: TrendSelection
}

function ServiceDetails({ view, point, issue, ref, format, resume }: {
  view: BoardProps['view']; point: Point; issue?: ApiIssue; ref: Ref<HTMLTableRowElement>; format: TrendFormat
  resume?: () => void
}) {
  if (view.kind === 'live' && !resume) return <ServiceTable report={view.activity} time={view.duration} />
  if (point.api === undefined) return null
  const time = format.time(point) + (view.kind === 'live' ? '' : ' UTC')
  return <ServiceTable report={point.api} ref={ref} selected={issue} time={time} resume={resume} />
}

function Board({ series, summary, board, view }: BoardProps) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  const { group: selected, choose } = board
  const { series: chart, pinned, checked, point, issue, gap, comparison, compare, pin, inspectMinute, inspectSource } = board.resolve(series)
  const details = useRef<HTMLDivElement>(null)
  const sourceRow = useRef<HTMLTableRowElement>(null)
  useLayoutEffect(() => { board.reveal(sourceRow.current ?? details.current) }, [board, point])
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
      <LiveIncidents summary={summary} series={series} range={view.duration} format={format} inspect={inspectMinute} />}
    <SummaryStrip series={series} summary={summary} format={format} selected={selected} choose={choose} />
    {hasData && point && <TrendTotals series={series} summary={summary} group={selected} format={format} />}
    {!hasData || !point ? <small role="status">{empty}</small> : <div className="trend-detail" ref={details} tabIndex={-1}>
      {service && summary.api && <RequestSummary api={summary.api} range={series.range} format={format} inspect={inspectSource} />}
      {gap && <GapContext gap={gap} format={format} selected={point.start} select={board.selectGapPeriod} />}
      <TrendChart series={chart} group={selected} format={format} checked={checked} pin={pin}
        title={service && series.scope === 'node' ? t.relayIncidents : t.trendGroups[selected]} />
      {view.kind !== 'live' && selected !== 'growth' && <PeriodDetails view={view} point={point} format={format}
        group={selected} comparison={comparison} change={compare} latest={checked === series.points.length - 1} />}
      {service && <ServiceDetails view={view} point={point} issue={issue} ref={sourceRow} format={format}
        resume={pinned ? () => board.inspectLatest('service') : undefined} />}
      <ScopeNote series={series} group={selected} gaps={gaps} />
      {service && view.kind === 'live' && <small>{t.activityScope} {t.serverErrorScope}</small>}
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
    {history.data && view.kind === 'fleet' && <GapLinks data={history.data} inspect={board.jump} />}
    {history.data && <HistoryHighlights data={history.data} jump={board.jump} />}
    <HistoryBoard view={view} board={board} history={history} />
  </>
}

export function NodeHistoryDialog({ api, range, relay, initialGroup, close, children }: {
  api: AuthorityClient; range: HistoryRange; relay: HistoryTarget; initialGroup: Group
  close: () => void; children?: ReactNode
}) {
  const board = useTrendSelection(initialGroup, relay.start)
  const dialog = useRef<HTMLDialogElement>(null)
  const title = useId()
  const t = useCopy(networkCopy)
  useLayoutEffect(() => {
    const element = dialog.current!
    element.showModal()
    return () => element.close()
  }, [])

  return <dialog ref={dialog} className="node-history-dialog" aria-labelledby={title}
    onCancel={close} onClick={event => { if (event.target === event.currentTarget) close() }}>
    <div className="node-trends trends">
      <header className="section-title">
        <h2 id={title}>{relay.alias ?? relay.id} · {t.history}</h2>
        <div className="actions">
          {relay.enrolled && <a href={nodeHref(relay.id, null)}>{t.nodeDetails}</a>}
          <button type="button" className="secondary" onClick={close}>{t.close}</button>
        </div>
      </header>
      {children}
      <Historical board={board} view={{ kind: 'node', api, range, node: relay.id }} />
    </div>
  </dialog>
}

export function FleetTrends({ api, nodes, trends, hourly }: {
  api: AuthorityClient; nodes: NodeDetails[]
  trends: FleetTrendNavigation
  hourly: HistoryResource
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { range, setRange, board, activity, series } = trends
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
