import { useMemo, useState } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { SampleDetails } from '../trends/SampleDetails'
import { trendFormat, type TrendFormat } from '../trends/format'
import type { Inspection } from '../trends/selection'
import { incidentCoverage } from '../trends/sampling'
import { HighlightTotal, HistoryHighlights } from '../trends/summary'
import type { HistoryData, HistoryResource } from '../trends/use-history'

const SHORTCUT_LIMIT = 2
type Inspect = (target: Inspection) => void

function Coverage({ data, stale }: { data: HistoryData; stale: boolean }) {
  const t = useCopy(networkCopy)
  const { status, gaps } = incidentCoverage(data.series.points)
  const { reportedBatchDrops, summary: { observation } } = data
  const quiet = !stale && !data.highlights.length
  if (status === 'complete' && !reportedBatchDrops) {
    return quiet && <small className="incident-clear"><Icon name="check" size={16} />{t.noIncidents}</small>
  }
  if (status === 'empty' && !reportedBatchDrops) return <small>{t.historyEmpty}</small>
  if (status === 'collecting' && !reportedBatchDrops) return <small>{t.collectingMinutes}</small>
  const label = status === 'partial' ? t.partialData : t.collectionLoss
  return <>
    {quiet && status === 'empty' && <small>{t.historyEmpty}</small>}
    {quiet && status === 'partial' && <small>{t.noSampledIncidents}</small>}
    <SampleDetails label={label}>
      {[...gaps].map(gap => <span key={gap}>
        {gap === 'collection' ? t.minutesCollected(observation.collected, observation.expected) : t.incidentGaps[gap]}
      </span>)}
      {!!reportedBatchDrops && <span>{t.droppedBatches(reportedBatchDrops)}</span>}
    </SampleDetails>
  </>
}

function shortcuts(highlights: Inspection[]) {
  // Keep relay outages visible even when both API sources report errors.
  const priority = highlights.filter(item => item.metric === 'timeout' || (item.metric === 'errors' && item.source === 'client'))
  return [...priority, ...highlights.filter(item => !priority.includes(item))].slice(0, SHORTCUT_LIMIT)
}

function IncidentDisclosure({ data, inspect, format }: {
  data: HistoryData; inspect: Inspect; format: TrendFormat
}) {
  const t = useCopy(networkCopy)
  const [expanded, setExpanded] = useState(false)
  return <>
    <div className="incident-actions">
      {!expanded && <div className="incident-shortcuts">
        {shortcuts(data.highlights).map(highlight => {
          const peak = t.peakPeriod + ' ' + format.time(highlight.peak) + ' UTC'
          return <button key={highlight.metric === 'errors' ? highlight.source : highlight.metric}
            type="button" className="quiet" title={peak} onClick={() => inspect(highlight)}>
            <HighlightTotal highlight={highlight} data={data} format={format} display="shortcut" />
            <span className="sr-only">{peak}</span>
            <Icon name="right" size={14} />
          </button>
        })}
      </div>}
      <button type="button" className="quiet incident-toggle" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
        {expanded ? t.fewerIncidents : t.allIncidentTypes(data.highlights.length)}
        <Icon name="down" size={15} />
      </button>
    </div>
    {expanded && <HistoryHighlights data={data} jump={inspect} />}
  </>
}

export function HourlyIncidents({ history, inspect }: {
  history: HistoryResource; inspect: Inspect
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { data, error, refresh } = history
  const first = data?.series.points[0]
  const format = useMemo(() => trendFormat(locale, 'hours'), [locale])
  return <section className="hourly-incidents" aria-label={t.hourlyIncidents}>
    <div className="incident-heading">
      <h2>{t.hourlyIncidents}</h2>
      {first && <small>{t.historySince(format.time(first))}</small>}
      {data && <Coverage data={data} stale={!!error} />}
      {!error && !data && <small role="status"><Icon name="loader" size={15} />{t.historyLoading}</small>}
      {error && data && <small className="incident-gap">{t.lastHistory} <DateStamp millis={data.receivedAt} /></small>}
    </div>
    <ReadError error={error} retry={refresh} />
    {data && (data.highlights.length > SHORTCUT_LIMIT
      ? <IncidentDisclosure data={data} inspect={inspect} format={format} />
      : <HistoryHighlights data={data} jump={inspect} />)}
  </section>
}
