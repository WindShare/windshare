import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { errorRate, type TrendFormat } from './format'
import { incomplete, type Group, type Metric, type Series, type Summary } from './series'

const incidents = ['errors', 'limited', 'refusals', 'pools'] as const

export function Incidents({ summary, range, show }: { summary: Summary; range: string; show?: () => void }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { values } = summary
  const active = incidents.filter(key => values[key])
  if (!active.length) return null
  const labels = { errors: t.serverErrors, limited: t.limited + ' 429', refusals: t.admissionRefusals, pools: t.fullPools }
  const totals = <>
    <Icon name="alert" size={16} />
    <span>{range}</span>
    {active.map(key => <span key={key} title={key === 'errors' ? t.serverErrorScope : undefined}>
      {labels[key]} <strong>{values[key]?.toLocaleString(locale)}</strong>
      {key === 'errors' && values.errors && values.requests ? ' (' + errorRate(values.errors, values.requests, locale) + ')' : null}
    </span>)}
  </>
  if (!show) return <div className="trend-alert" data-error={!!values.errors}>{totals}</div>
  return <button type="button" className="trend-alert" data-error={!!values.errors} onClick={show}>
    {totals}<Icon name="right" size={16} />
  </button>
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
        data-gap={relay && point?.coverage && incomplete(point.coverage)} />
    })}
  </svg>
}

type Card = { group: Group; metric: keyof Summary['values']; label: string }

export function SummaryStrip({ series, summary, selected, choose, format }: {
  series: Series; summary: Summary; selected: Group | null; choose: (group: Group) => void; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const fleet = series.scope === 'fleet'
  const { values, coverage, apiSamples, observed } = summary
  const cards: Card[] = [
    { group: 'bandwidth', metric: 'egress', label: summary.peakWindow ? t.peakWindows[summary.peakWindow] : t.peakEgress },
    { group: 'load', metric: 'sessions', label: t.peakSessions },
  ]
  if (fleet) cards.push(
    { group: 'growth', metric: 'created', label: t.accountsCreated },
    { group: 'service', metric: 'requests', label: t.requests },
  )
  else cards.push({ group: 'service', metric: 'refusals', label: t.admissionRefusals })
  const hints = { none: t.noRelaySamples, partial: t.partialCoverage, unknown: t.unknownCoverage, complete: null }
  const sparseApi = fleet && apiSamples < observed
  const coverageNote = [hints[coverage], sparseApi && 'API · ' + t.samples(apiSamples, observed)].filter(Boolean).join(' · ')

  return <>
    <div className="trend-groups" data-scope={series.scope}>
      {cards.map(({ group, metric, label }) => {
        const title = group === 'service' && !fleet ? t.relayIncidents : t.trendGroups[group]
        const value = values[metric]
        const state = fleet ? { 'aria-expanded': selected === group } : { 'aria-pressed': selected === group }
        return <button key={group} type="button" data-group={group} {...state} onClick={() => choose(group)}>
          <span className="trend-topic">{title}{fleet && <Icon name="down" size={15} />}</span>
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
