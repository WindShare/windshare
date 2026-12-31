import { useState } from 'react'
import { Icon } from '../../ui/Icon'
import { Bytes, ReadError } from '../../ui/layout'
import { useCopy } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { Breakdown } from '../fleet/breakdown'
import { MissingMetric } from '../fleet/metrics'
import { useMonitor } from '../fleet/use-monitor'
import { networkCopy } from '../locales'
import type { NodeDetails } from '../model'
import type { TrendFormat } from './format'
import { primaryIncident } from './incidents'
import type { Comparison, HistoryRange, HistoryTarget } from './model'
import { columns as allColumns, hasIncident, rank, type Column, type Sort } from './ranking'
import { historyPoint, incomplete, type Group, type Point } from './series'
import './comparison.css'

function MetricValue({ column, point, format }: { column: Column; point: Point; format: TrendFormat }) {
  const t = useCopy(networkCopy)
  const missing = <MissingMetric label={t.noSample} />
  if (column === 'utilization') {
    const peak = point.nodePeak
    if (!peak?.capacityMbps) return missing
    return <span title={format.peakLabels[peak.window] + ' · ' + format.value('egress', peak.bps, peak.capacityMbps)}>
      {format.utilization(peak.bps, peak.capacityMbps)}
    </span>
  }
  const n = point.values[column]
  if (n === undefined) return missing
  return typeof n === 'bigint' ? <Bytes value={String(n)} /> : format.value(column, n)
}

interface TableProps {
  nodes: NodeDetails[]
  format: TrendFormat
  sort: Sort
  change: (sort: Sort) => void
  inspect: (relay: HistoryTarget) => void
}

function Table({ report, nodes, format, sort, change, inspect }: TableProps & { report: Comparison }) {
  const t = useCopy(networkCopy)
  const aliases = new Map(nodes.map(({ spec }) => [spec.node_key, spec.alias]))
  const labels = { ...format.labels, utilization: t.atPeak, pools: t.poolSamples }
  const rows = Object.entries(report.nodes).map(([id, period]) => ({
    id, alias: period.coverage?.scope === 'node' ? period.coverage.alias : aliases.get(id),
    point: historyPoint(period, 'node'),
  })).sort((a, b) => rank(a.point, b.point, sort) || (a.alias ?? a.id).localeCompare(b.alias ?? b.id))
  if (!rows.length) return <small role="status">{t.noRelaySamples}</small>
  const columns = allColumns.filter(column => {
    if (column !== 'timeoutSeconds' && column !== 'connectionRefusals') return true
    return sort.column === column || rows.some(row => row.point.values[column])
  })
  const reversed = sort.direction === 'ascending' ? 'descending' : 'ascending'
  function select(column: Column) {
    change({ column, direction: sort.column === column ? reversed : 'descending' })
  }
  return <div className="comparison-rows">
    <div className="comparison-order" data-direction={sort.direction}>
      <select aria-label={t.sortNodes} value={sort.column} onChange={event => select(event.target.value as Column)}>
        {columns.map(key => <option key={key} value={key}>{labels[key]}</option>)}
      </select>
      <button className="secondary" type="button" onClick={() => select(sort.column)}>{t[sort.direction]}
        <Icon name="down" size={15} />
      </button>
    </div>
    <table className="breakdown-table comparison-table" aria-label={t.compareNodes}>
      <thead><tr>
        <th scope="col">{t.reportingNode}</th>
        {columns.map(key => <th key={key} scope="col" aria-sort={sort.column === key ? sort.direction : undefined}>
          <button type="button" className="quiet" onClick={() => select(key)}>
            {labels[key]}<Icon name="down" size={15} />
          </button>
        </th>)}
      </tr></thead>
      <tbody>{rows.map(({ id, alias, point }) => <tr key={id} data-silent={point.values.sessions === undefined}>
        <th scope="row">
          <button type="button" className="quiet" title={id}
            onClick={() => inspect({ id, alias, enrolled: aliases.has(id), start: point.start })}>
            {alias ?? id.slice(0, 10) + '…'} <Icon name="right" size={15} />
          </button>
          {point.coverage && incomplete(point.coverage) && <small>{format.sources(point)}</small>}
          {!!point.values.timeoutSeconds && <small>{format.timeout(point)}</small>}
        </th>
        {columns.map(key => <td key={key} data-label={labels[key]} data-metric={key}
          data-incident={hasIncident(key, point)}>
          <MetricValue column={key} point={point} format={format} />
        </td>)}
      </tr>)}</tbody>
    </table>
  </div>
}

interface Query {
  api: AuthorityClient
  range: HistoryRange
  latest: boolean
}

function PeriodNodes({ api, range, start, latest, ...table }: Query & TableProps & { start: number }) {
  const t = useCopy(networkCopy)
  const [report, accept] = useState<Comparison>()
  // A closed bucket needs a single successful read. The chart keeps polling
  // independently, so hovering and refreshing the overview never rescan it.
  const { error, refresh } = useMonitor({
    scope: range + '/' + start, receivedAt: null, watching: latest || !report,
    read: signal => api.compareNodes(range, start, signal), accept,
  })
  return <>
    <ReadError error={error} retry={refresh} />
    {report ? <Table report={report} {...table} /> : !error &&
      <span className="resource-loading" role="status"><Icon name="loader" />{t.historyLoading}</span>}
  </>
}

function preferredColumn(group: Group, point: Point): Column {
  if (point.values.timeoutSeconds && point.values.sessions === undefined) return 'timeoutSeconds'
  if (group === 'load') return 'high'
  if (group === 'service') return primaryIncident(point.values)
  return 'utilization'
}

export type ComparisonState =
  | { kind: 'collapsed' | 'expanded'; sort?: Sort }
  | { kind: 'highlight'; sort: Sort }

export function NodeComparison({ point, format, group, nodes, state, change, inspect, ...query }: Query & {
  point: Point; format: TrendFormat; group: Group; nodes: NodeDetails[]
  state: ComparisonState; change: (state: ComparisonState) => void
  inspect: TableProps['inspect']
}) {
  const t = useCopy(networkCopy)
  const order = state.sort ?? { column: preferredColumn(group, point), direction: 'descending' }
  function toggle(open: boolean) {
    // Only an explicit sort should become a preference when the table is reopened.
    change({ kind: open ? 'expanded' : 'collapsed', sort: state.kind === 'highlight' ? undefined : state.sort })
  }
  return <Breakdown className="comparison" title={t.compareNodes} coverage={format.time(point) + ' UTC'} summary={null}
    disclosure={{ open: state.kind !== 'collapsed', toggle }}>
    {order.column === 'timeoutSeconds' && <small>{t.timeoutScope}</small>}
    <PeriodNodes key={point.start + '/' + query.latest} start={point.start} {...query} nodes={nodes} format={format}
      sort={order} change={sort => change({ kind: 'expanded', sort })} inspect={inspect} />
  </Breakdown>
}
