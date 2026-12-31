import { useId, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { SECONDS_PER_MINUTE } from '../duration'
import { Breakdown } from '../fleet/breakdown'
import { StaleSnapshot } from '../fleet/status'
import type { Fleet } from '../fleet/use-fleet'
import { networkCopy } from '../locales'
import type { NodeDetails } from '../model'
import { nodeHref } from '../navigation/routes'
import { SampleDetails } from './SampleDetails'
import { TrendChart, TrendTotals } from './chart'
import { NodeComparison } from './comparison'
import type { ComparisonState } from './comparison/ranking'
import { partialGroup } from './sampling'
import { activityDuration, trendFormat, type TrendFormat } from './format'
import type { Activity, HistoryRange, HistoryTarget } from './model'
import { useTrendRange, type TrendSelection } from './use-trends'
import { metrics, summarize, type Group, type Point, type Series, type Summary } from './series'
import { ListenerCounts, RequestSummary, ServiceIncident, ServiceTable } from './services'
import { HistoryPeaks, LiveIncidents, SummaryStrip } from './summary'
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
    service: fleet ? [live ? t.activityScope : t.historicalApi, t.serverErrorScope, t.refusalTrend].join(' ') : t.refusalTrend,
  }
  const legend = gaps && t.historyLegend
  if (!notes[group]) return legend && <small>{legend}</small>
  return <details className="trend-scope">
    <summary><span>{t.metricScope}{legend && ' · ' + legend}</span><Icon name="down" size={14} /></summary>
    {notes[group]}
  </details>
}

type HistoryView = { api: AuthorityClient; range: HistoryRange } & (
  | { kind: 'fleet'; nodes: NodeDetails[] }
  | { kind: 'node'; node: string }
)

function PeriodDetails({ view, point, format, group, points, comparison, change }: {
  view: HistoryView; point: Point; format: TrendFormat; group: Group; points: Series['points']
  comparison: ComparisonState; change: (state: ComparisonState) => void
}) {
  const [selected, inspect] = useState<HistoryTarget>()
  const time = format.time(point) + ' UTC'
  return <>
    {group === 'service' && <ListenerCounts point={point} time={time} />}
    {view.kind === 'fleet' && <NodeComparison api={view.api} range={view.range} nodes={view.nodes}
      group={group} point={point} points={points} format={format} state={comparison} change={change} inspect={inspect} />}
    {selected && <NodeHistoryDialog api={view.api} range={view.range} relay={selected} initialGroup={group}
      close={() => inspect(undefined)} />}
  </>
}

interface BoardProps {
  view: HistoryView | { kind: 'live'; activity: Activity; duration: string }
  series: Series
  summary: Summary
  board: TrendSelection
  children?: ReactNode
}

function Board({ series, summary, board, view, children }: BoardProps) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  const { group: selected, choose, inspectService } = board
  const { index, point, focus, comparison, compare, pin, resume, emphasis } = board.resolve(series)
  const service = selected === 'service'
  const totals = view.kind === 'live' && !resume
  const report = totals ? view.activity : point?.api
  const zone = view.kind === 'live' ? '' : ' UTC'
  const time = totals ? view.duration : point && format.time(point) + zone
  const title = service && series.scope === 'node' ? t.relayIncidents : t.trendGroups[selected]
  const gaps = series.points.some(row => row && partialGroup(row, selected))
  const hasData = (view.kind !== 'live' && gaps)
    || metrics(series, selected).some(key => series.points.some(row => row?.values[key] !== undefined))

  // Daily accounting can still supply recorded bytes when every heartbeat is missing.
  const relayOnly = selected === 'load' || (selected === 'bandwidth' && summary.values.recorded === undefined)
  const empty = relayOnly && summary.values.sessions === undefined ? t.noRelaySamples : t.historyEmpty
  return <>
    <SummaryStrip series={series} summary={summary} format={format} selected={selected} choose={choose} />
    <div className="trend-meta">
      {hasData && point && <TrendTotals series={series} summary={summary} group={selected} format={format} />}
      {service && summary.api && <RequestSummary api={summary.api} range={series.range} format={format} inspect={inspectService} />}
      {view.kind === 'live'
        ? <LiveIncidents summary={summary} series={series} format={format} inspect={inspectService} inspectRefusal={board.inspectRefusal} />
        : children}
    </div>
    {!hasData || !point ? <small role="status">{empty}</small> : <div className="trend-detail"
      role="group" aria-label={emphasis ? format.labels[emphasis] : title}>
      {focus && time && <ServiceIncident focus={focus} time={time} />}
      <TrendChart series={series} group={selected} format={format} index={index} pin={pin} resume={resume} emphasis={emphasis}
        title={title} />
      {view.kind !== 'live' && selected !== 'growth' && <PeriodDetails view={view} point={point} format={format}
        group={selected} comparison={comparison} change={compare} points={series.points} />}
      {service && report !== undefined && time && <ServiceTable report={report} time={time} selected={focus} />}
      <ScopeNote series={series} group={selected} gaps={gaps} />
    </div>}
  </>
}

function HistoryBoard({ view, board, history }: { view: HistoryView; board: TrendSelection; history: HistoryResource }) {
  const t = useCopy(networkCopy)
  const { data, error } = history
  if (!data) return error ? <ReadError error={error} retry={history.refresh} /> :
    <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>
  const { series, summary, empty, usageUnavailable } = data
  const drops = data.reportedBatchDrops
  return <>
    <ReadError error={error} retry={history.refresh} />
    {error && <small className="trend-coverage" data-gap="true">{t.lastHistory} <DateStamp millis={data.receivedAt} /></small>}
    {!!drops && <SampleDetails label={t.collectionLoss}>{t.droppedBatches(drops)}</SampleDetails>}
    {empty ? <small role="status">{t.historyEmpty}</small> :
      <Board series={series} summary={summary} board={board} view={view}>
        <HistoryPeaks data={data} jump={board.jump} />
      </Board>}
    {usageUnavailable && <small>{t.usageUnavailable}</small>}
  </>
}

function Historical({ view, board }: { view: HistoryView; board: TrendSelection }) {
  const history = useHistory(view)
  return <HistoryBoard view={view} board={board} history={history} />
}

export function NodeHistoryDialog({ api, range, relay, initialGroup, close, children }: {
  api: AuthorityClient; range: HistoryRange; relay: HistoryTarget; initialGroup: Group
  close: () => void; children?: ReactNode
}) {
  const { board } = useTrendRange(range, initialGroup, relay.start)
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

export function FleetTrends({ fleet, nodes, trends, history }: {
  fleet: Fleet; nodes: NodeDetails[]
  trends: { range: Range; setRange: (range: Range) => void; board: TrendSelection; series: Series; activity: Activity; back: () => void }
  history: Record<HistoryRange, HistoryResource>
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { range, setRange, board, activity, series } = trends
  const summary = useMemo(() => summarize(series), [series])
  const { window_seconds } = activity
  const starting = activity.minutes.includes(null)
  const duration = activityDuration(activity, locale)

  const view = { kind: 'fleet' as const, api: fleet.api, nodes }
  useLayoutEffect(() => { window.scrollTo(0, 0) }, [range])
  return <div className="view fleet-trends">
    <header className="trend-toolbar">
      <button type="button" className="quiet" onClick={trends.back}>
        <Icon name="back" size={16} />{t.backToOverview}
      </button>
      <h1>{t.networkTrends}</h1>
      <Ranges options={['live', 'hours', 'days']} range={range} select={setRange}
        liveLabel={t.activityWindow(window_seconds / SECONDS_PER_MINUTE)} />
    </header>
    <div className="panel fleet-breakdown trends">
      {range === 'live' && <>
        {fleet.error && <StaleSnapshot />}
        {starting && <small>{duration}</small>}
        <Board series={series} summary={summary} board={board} view={{ kind: 'live', activity, duration }} />
      </>}
      {range !== 'live' && <HistoryBoard key={range} board={board} view={{ ...view, range }} history={history[range]} />}
    </div>
  </div>
}

export function NodeTrends({ api, node }: { api: AuthorityClient; node: string }) {
  const t = useCopy(networkCopy)
  const { range, setRange, board } = useTrendRange<HistoryRange>('hours')
  return <Breakdown className="node-trends" title={t.history} coverage={t.hours + ' · ' + t.days} summary={null}>
    <Ranges options={['hours', 'days']} range={range} select={setRange} />
    <Historical key={range} board={board} view={{ kind: 'node', api, range, node }} />
  </Breakdown>
}
