import { useMemo, useRef, useState } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { ConnectionRefusals } from '../model'
import type { ApiIssue } from './api-summary'
import { errorCount, trendFormat, type TrendFormat } from './format'
import { peakPeriod, type Highlight } from './highlights'
import { primaryIncident, type RelayIncident } from './incidents'
import { collectionGap, previewSamples, trendCoverage, type PreviewMetric } from './sampling'
import type { Group, Series, Summary } from './series'
import { Sparkline } from './Sparkline'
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

export function HighlightTotal({ highlight, data, format, display }: {
  highlight: Highlight; data: HistoryData; format: TrendFormat; display: 'shortcut' | 'detail'
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { metric } = highlight
  if (metric === 'errors') {
    const { source, service, rangeCounts } = highlight
    return <span className="error-total" title={t.serverErrorScope}>
      <span>{t.apiSources[source]} · {t.serverErrors}</span>
      <strong>{errorCount(rangeCounts, locale, display === 'shortcut' ? 'count' : 'fraction')}</strong>
      {display === 'detail' && service && <span className="error-origin">{t.errorOrigin(t.apiGroups[service])}</span>}
    </span>
  }
  if (metric === 'timeout') {
    const { timeout } = highlight
    if (timeout.scope === 'node') return <span title={t.timeoutScope}>
      {t.totalTimeout} <strong>{format.value('timeoutSeconds', timeout.totalSeconds)}</strong>
    </span>
    return <span title={t.timeoutScope}>
      {display === 'shortcut' ? t.peakTimeoutNodes : t.heartbeatOverdue} <strong>{t.affectedNodes(timeout.affectedNodes)}</strong>
    </span>
  }
  const { values } = data.summary
  if (metric !== 'high') return <IncidentTotal metric={metric} values={values} reason={highlight.reason} />
  const fleet = data.series.scope === 'fleet'
  return <span title={fleet ? t.fleetLoad : t.nodeHighLoad}>
    {fleet ? t.fleetHighTotal : t.nodeHighTotal} <strong>{format.value(metric, values.high!)}</strong>
  </span>
}

function useIncidentPeaks(count: number) {
  const t = useCopy(networkCopy)
  const toggle = useRef<HTMLButtonElement>(null)
  const [open, setOpen] = useState(false)
  function close() {
    setOpen(false)
    toggle.current?.focus({ preventScroll: true })
  }
  const trigger = count > 0 && <button type="button" className="quiet incident-peaks" ref={toggle}
    aria-expanded={open} onClick={() => setOpen(!open)}>
    {t.incidentPeaks(count)} <Icon name="down" size={14} />
  </button>
  return { trigger, open: open && count > 0, close }
}

export function HistoryPeaks({ data, jump }: { data: HistoryData; jump: (highlight: Highlight) => void }) {
  const { trigger, open, close } = useIncidentPeaks(data.highlights.length)
  if (data.series.scope === 'node') return <HistoryHighlights data={data} jump={jump} />
  return <>{trigger}{open && <HistoryHighlights data={data} jump={highlight => { close(); jump(highlight) }} />}</>
}

export function LiveIncidents({ summary, series, format, inspect, inspectRefusal }: {
  summary: Summary; series: Series; format: TrendFormat
  inspect: (start: number, issue: ApiIssue) => void; inspectRefusal: (start: number) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { values, api } = summary
  const refusal = peakPeriod(series.points, 'refusals')
  const count = (api?.errors.length ?? 0) + Number(!!refusal)
  const { trigger, open, close } = useIncidentPeaks(count)
  return <>{trigger}{open && <div className="trend-alert">
    {api?.errors.map(({ source, peak }) => {
      const service = source === 'client' && api.clientErrorOrigin
      return <button type="button" key={source} data-error="true"
        onClick={() => { close(); inspect(peak.start, { source, counter: 'server_errors' }) }}>
        <span title={t.serverErrorScope}>
          {t.apiSources[source]} · {t.serverErrors}
          {' '}<strong>{errorCount(api.totals[source], locale, 'fraction')}</strong>
        </span>
        {service && <span>{t.errorOrigin(t.apiGroups[service])}</span>}
        <span>{t.peakPeriod} {format.peak(peak)}</span><Icon name="right" size={14} />
      </button>
    })}
    {refusal && <button type="button" onClick={() => { close(); inspectRefusal(refusal.start) }}>
      <IncidentTotal metric="refusals" values={values} />
      <span>{t.peakPeriod} {format.peak(refusal)}</span><Icon name="right" size={14} />
    </button>}
  </div>}</>
}

export function HistoryHighlights({ data, jump }: {
  data: HistoryData; jump: (highlight: Highlight) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { highlights, series } = data
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  if (!highlights.length || series.range === 'live') return null
  return <div className="trend-highlights" role="group" aria-label={t[series.range]}>
    {highlights.map(highlight => {
      const { metric, peak } = highlight
      const key = metric === 'errors' ? metric + '-' + highlight.source : metric
      let amount
      if (metric === 'errors') amount = highlight.peakCounts.server_errors.toLocaleString(locale)
      if (metric === 'timeout' && highlight.timeout.scope === 'node') amount = format.value('timeoutSeconds', highlight.timeout.peakSeconds)
      const label = t.peakPeriod + ' ' + (amount ? amount + ' · ' : '')
      return <button key={key} type="button" data-metric={metric}
        onClick={() => jump(highlight)}>
        <HighlightTotal highlight={highlight} data={data} format={format} display="detail" />
        <span className="highlight-time" title={format.time(peak) + ' UTC'}>
          <span>{label + format.peak(peak)}&nbsp;UTC</span>
          <Icon name="right" size={14} />
        </span>
      </button>
    })}
  </div>
}

type Card = { group: Group; metric: PreviewMetric; label: string }

export function SummaryStrip({ series, summary, selected, choose, format }: {
  series: Series; summary: Summary; selected: Group; choose: (group: Group) => void; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const fleet = series.scope === 'fleet'
  const { values, observation } = summary
  const coverage = trendCoverage(series, selected)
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
  const hints = { none: selected === 'service' ? t.noRelaySamples : null, partial: t.partialData,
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
            {value !== undefined && <Sparkline preview={previewSamples(series, metric)} />}
          </span>
        </button>
      })}
    </div>
    {coverageNote && <small className="trend-coverage">{coverageNote}</small>}
  </>
}
