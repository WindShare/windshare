import { useMemo } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { errorRate, trendFormat, type TrendFormat } from './format'
import type { Highlight, IncidentSource } from './highlights'
import { incidentKeys, primaryIncident, type Incident } from './incidents'
import { collectionGap, incomplete, type Group, type Metric, type Series, type Summary } from './series'
import type { HistoryData } from './use-history'

function IncidentTotal({ metric, values, source }: { metric: Incident; values: Summary['values']; source?: IncidentSource }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const labels = { errors: t.serverErrors, limited: t.limited + ' (429)', refusals: t.admissionRefusals,
    connectionRefusals: t.listenerRefusals, pools: t.fullPools }
  const scope = { errors: t.serverErrorScope, connectionRefusals: t.refusalScope, refusals: t.refusalScope, limited: '', pools: '' }
  return <span title={scope[metric] || undefined}>
    {labels[metric]} <strong>{values[metric]?.toLocaleString(locale)}</strong>
    {metric === 'errors' && values.errors && values.requests ? ' (' + errorRate(values.errors, values.requests, locale) + ')' : null}
    {source && ' · ' + ('service' in source ? t.apiGroups[source.service] : t.refusalKinds[source.reason])}
  </span>
}

function HighlightTotal({ highlight, values, fleet, format }: {
  highlight: Highlight; values: Summary['values']; fleet: boolean; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const { metric } = highlight
  if (metric === 'missing') {
    const { gap } = highlight
    if (gap.scope === 'fleet') return <span title={t.fleetGapScope}>
      {format.fleetGap} <strong>{format.value('gapMinutes', gap.minutes)}</strong>
      {' '}<span className="gap-count">· {t.affectedNodes(gap.affectedNodes)}</span>
    </span>
    const single = gap.minutes === gap.totalMinutes
    return <span title={t.missingScope}>
      {single ? t.heartbeatGap : t.longestGap} <strong>{format.value('gapMinutes', gap.minutes)}</strong>
      {!single && ' · ' + t.gapTotal + ' ' + format.value('gapMinutes', gap.totalMinutes)}
    </span>
  }
  if (metric !== 'high') return <IncidentTotal metric={metric} values={values} source={highlight.source} />
  return <span title={fleet ? t.fleetLoad : t.nodeHighLoad}>
    {fleet ? t.fleetHighTotal : t.nodeHighTotal} <strong>{format.value(metric, values.high!)}</strong>
  </span>
}

export function LiveIncidents({ summary, range, show }: { summary: Summary; range: string; show?: () => void }) {
  const { values } = summary
  const active = incidentKeys.filter(key => values[key])
  if (!active.length) return null
  const totals = <>
    <Icon name="alert" size={16} />
    <span>{range}</span>
    {active.map(key => <IncidentTotal key={key} metric={key} values={values} />)}
  </>
  if (!show) return <div className="trend-alert" data-error={!!values.errors}>{totals}</div>
  return <button type="button" className="trend-alert" data-error={!!values.errors} onClick={show}>
    {totals}<Icon name="right" size={16} />
  </button>
}

export function HistoryHighlights({ data, jump }: {
  data: HistoryData; jump: (highlight: Highlight) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { highlights, series, summary } = data
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  if (!highlights.length || series.range === 'live') return null
  return <div className="trend-highlights" role="group" aria-label={t[series.range]}>
    {highlights.map(highlight => {
      const { metric, peak } = highlight
      const run = metric === 'missing' && highlight.gap.scope === 'node' && highlight.gap.longest
      return <button key={metric} type="button" data-metric={metric}
        data-isolated={metric === 'missing' && highlight.isolated} onClick={() => jump(highlight)}>
        <HighlightTotal highlight={highlight} values={summary.values} fleet={series.scope === 'fleet'} format={format} />
        <span className="highlight-time" title={run ? undefined : format.time(peak) + ' UTC'}>
          {run ? format.gapRange(run) : t.peakPeriod + ' ' + format.peak(peak)} UTC <Icon name="right" size={14} />
        </span>
      </button>
    })}
  </div>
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
        data-gap={relay ? point?.coverage && incomplete(point.coverage) : collectionGap(point?.apiCoverage)} />
    })}
  </svg>
}

type Card = { group: Group; metric: keyof Summary['values']; label: string }

export function SummaryStrip({ series, summary, selected, choose, format }: {
  series: Series; summary: Summary; selected: Group; choose: (group: Group) => void; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const fleet = series.scope === 'fleet'
  const { values, coverage, apiCoverage } = summary
  const cards: Card[] = [
    { group: 'bandwidth', metric: 'egress', label: summary.peakWindow ? t.peakWindows[summary.peakWindow] : t.peakEgress },
    { group: 'load', metric: 'sessions', label: t.peakSessions },
  ]
  if (fleet) cards.push(
    { group: 'service', metric: 'requests', label: t.requests },
    { group: 'growth', metric: 'created', label: t.accountsCreated },
  )
  else {
    const metric = primaryIncident(values)
    cards.push({ group: 'service', metric, label: format.labels[metric] })
  }
  const hints = { none: selected === 'service' ? t.noRelaySamples : null, partial: t.partialCoverage,
    unknown: t.unknownCoverage, complete: null, collecting: null }
  const sparseApi = collectionGap(apiCoverage)
  const coverageNote = [hints[coverage], sparseApi && t.apiCollected(apiCoverage.collected, apiCoverage.expected)].filter(Boolean).join(' · ')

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
    {coverageNote && <small className="trend-coverage" data-gap={coverage === 'partial' || sparseApi}>{coverageNote}</small>}
  </>
}
