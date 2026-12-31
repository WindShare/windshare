import { useMemo } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { ConnectionRefusals } from '../model'
import type { ApiIssue } from './api-summary'
import { errorCount, trendFormat, type TrendFormat } from './format'
import { peakPeriod, type Highlight } from './highlights'
import { primaryIncident, type RelayIncident } from './incidents'
import { collectionGap, incomplete, type Group, type Metric, type Series, type Summary } from './series'
import type { HistoryData } from './use-history'

function IncidentTotal({ metric, values, reason }: {
  metric: RelayIncident; values: Summary['values']; reason?: keyof ConnectionRefusals
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const labels = { refusals: t.admissionRefusals, connectionRefusals: t.listenerRefusals, pools: t.fullPools }
  return <span title={metric === 'pools' ? undefined : t.refusalScope}>
    {labels[metric]} <strong>{values[metric]?.toLocaleString(locale)}</strong>
    {reason && ' · ' + t.refusalKinds[reason]}
  </span>
}

function HighlightTotal({ highlight, values, fleet, format }: {
  highlight: Highlight; values: Summary['values']; fleet: boolean; format: TrendFormat
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { metric } = highlight
  if (metric === 'errors') {
    const { source, service, rangeCounts } = highlight
    return <span className="error-total" title={t.serverErrorScope}>
      <span>{t.apiSources[source]} · {t.serverErrors}</span>
      <strong>{errorCount(rangeCounts, locale, 'fraction')}</strong>
      {service && <span className="error-origin">{t.errorOrigin(t.apiGroups[service])}</span>}
    </span>
  }
  if (metric === 'timeout') {
    const { timeout } = highlight
    return <span title={t.timeoutScope}>{timeout.scope === 'fleet' ? t.heartbeatOverdue : t.totalTimeout}{' '}
      <strong>{timeout.scope === 'fleet' ? t.affectedNodes(timeout.affectedNodes) : format.value('timeoutSeconds', timeout.totalSeconds)}</strong>
    </span>
  }
  if (metric !== 'high') return <IncidentTotal metric={metric} values={values} reason={highlight.reason} />
  return <span title={fleet ? t.fleetLoad : t.nodeHighLoad}>
    {fleet ? t.fleetHighTotal : t.nodeHighTotal} <strong>{format.value(metric, values.high!)}</strong>
  </span>
}

export function LiveIncidents({ summary, series, range, format, inspect }: {
  summary: Summary; series: Series; range: string; format: TrendFormat; inspect: (start: number, issue?: ApiIssue) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { values, api } = summary
  const refusal = peakPeriod(series.points, 'refusals')
  if (!api?.errors.length && !refusal) return null
  return <div className="trend-alert">
    <span>{range}</span>
    {api?.errors.map(({ source, peak }) => {
      const service = source === 'client' && api.clientErrorOrigin
      return <button type="button" key={source} data-error="true"
        onClick={() => inspect(peak.start, { source, counter: 'server_errors' })}>
        <span title={t.serverErrorScope}>
          {t.apiSources[source]} · {t.serverErrors}
          {' '}<strong>{errorCount(api.totals[source], locale, 'fraction')}</strong>
        </span>
        {service && <span>{t.errorOrigin(t.apiGroups[service])}</span>}
        <span>{t.peakPeriod} {format.peak(peak)}</span><Icon name="right" size={14} />
      </button>
    })}
    {refusal && <button type="button" onClick={() => inspect(refusal.start)}>
      <IncidentTotal metric="refusals" values={values} />
      <span>{t.peakPeriod} {format.peak(refusal)}</span><Icon name="right" size={14} />
    </button>}
  </div>
}

export function HistoryHighlights({ data, jump }: {
  data: HistoryData; jump: (highlight: Highlight) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { highlights, series, summary, reportedBatchDrops } = data
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  const backlog = reportedBatchDrops ? <small className="monitor-backlog">{t.droppedBatches(reportedBatchDrops)}</small> : null
  if (!highlights.length || series.range === 'live') return backlog
  const peaks = <div className="trend-highlights" role="group" aria-label={t[series.range]}>
    {highlights.map(highlight => {
      const { metric, peak } = highlight
      const key = metric === 'errors' ? metric + '-' + highlight.source : metric
      let amount
      if (metric === 'errors') amount = highlight.peakCounts.server_errors.toLocaleString(locale)
      if (metric === 'timeout' && highlight.timeout.scope === 'node') amount = format.value('timeoutSeconds', highlight.timeout.peakSeconds)
      const label = t.peakPeriod + ' ' + (amount ? amount + ' · ' : '')
      return <button key={key} type="button" data-metric={metric}
        onClick={() => jump(highlight)}>
        <HighlightTotal highlight={highlight} values={summary.values} fleet={series.scope === 'fleet'} format={format} />
        <span className="highlight-time" title={format.time(peak) + ' UTC'}>
          <span>{label + format.peak(peak)}&nbsp;UTC</span>
          <Icon name="right" size={14} />
        </span>
      </button>
    })}
  </div>
  return <>{backlog}{peaks}</>
}

const STRIDE = 5
const HEIGHT = 24
const MIN_HEIGHT = 2

function Sparkline({ series, metric }: { series: Series; metric: Metric }) {
  const peak = Math.max(...series.points.map(point => Number(point?.values[metric] ?? 0)))
  const relay = metric !== 'created' && metric !== 'requests'
  return <svg aria-hidden="true" viewBox={`0 0 ${series.points.length * STRIDE} ${HEIGHT}`} preserveAspectRatio="none">
    {series.points.map((point, index) => {
      const n = point?.values[metric]
      const x = index * STRIDE
      if (n === undefined) return <path key={index} d={`M${x} ${HEIGHT - 1}h2`} />
      const height = n ? Math.max(MIN_HEIGHT, HEIGHT * Number(n) / peak) : 1
      return <rect key={index} x={x} width={STRIDE - 1} y={HEIGHT - height} height={height} rx="1"
        data-gap={collectionGap(point?.observation) || (relay && point?.coverage && incomplete(point.coverage))} />
    })}
  </svg>
}

type Card = { group: Group; metric: keyof Summary['values']; label: string }

export function SummaryStrip({ series, summary, selected, choose, format }: {
  series: Series; summary: Summary; selected: Group; choose: (group: Group) => void; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const fleet = series.scope === 'fleet'
  const { values, coverage, observation } = summary
  const cards: Card[] = [
    { group: 'bandwidth', metric: 'egress', label: summary.peakWindow ? t.peakWindows[summary.peakWindow] : t.peakEgress },
    { group: 'load', metric: 'sessions', label: t.peakSessions },
  ]
  if (fleet) cards.push(
    { group: 'service', metric: 'requests', label: t.totalRequests },
    { group: 'growth', metric: 'created', label: t.accountsCreated },
  )
  else {
    const metric = primaryIncident(values)
    cards.push({ group: 'service', metric, label: format.labels[metric] })
  }
  const hints = { none: selected === 'service' ? t.noRelaySamples : null, partial: t.partialCoverage,
    unknown: t.unknownCoverage, complete: null, collecting: null }
  const sparse = collectionGap(observation)
  const coverageNote = sparse ? format.collection(observation) : hints[coverage]

  return <>
    <div className="trend-groups" data-scope={series.scope}>
      {cards.map(({ group, metric, label }) => {
        const title = group === 'service' && !fleet ? t.relayIncidents : t.trendGroups[group]
        const value = values[metric]
        return <button key={group} type="button" data-group={group} aria-pressed={selected === group} onClick={() => choose(group)}>
          <span className="trend-topic">{title}</span>
          <span className="trend-preview"><span>{label} <strong title={value === undefined ? t.noSample : undefined}>
            {value === undefined ? '—' : format.value(metric, value)}
          </strong></span>
            {value !== undefined && <Sparkline series={series} metric={metric} />}
          </span>
        </button>
      })}
    </div>
    {coverageNote && <small className="trend-coverage" data-gap={coverage === 'partial' || sparse}>{coverageNote}</small>}
  </>
}
