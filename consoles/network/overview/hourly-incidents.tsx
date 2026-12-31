import { useMemo } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { SampleDetails } from '../trends/SampleDetails'
import { trendFormat } from '../trends/format'
import type { Inspection } from '../trends/selection'
import { incidentCoverage } from '../trends/sampling'
import { HistoryHighlights } from '../trends/summary'
import type { HistoryData, HistoryResource } from '../trends/use-history'

function Coverage({ data }: { data: HistoryData }) {
  const t = useCopy(networkCopy)
  const { status, gaps } = incidentCoverage(data.series.points)
  const { reportedBatchDrops, summary: { observation } } = data
  const quiet = !data.highlights.length
  if (status === 'complete' && !reportedBatchDrops) {
    return quiet && <small className="incident-clear"><Icon name="check" size={16} />{t.noIncidents}</small>
  }
  if (status === 'empty' && !reportedBatchDrops) return <small>{t.historyEmpty}</small>
  if (status === 'collecting' && !reportedBatchDrops) return <small>{t.collectingMinutes}</small>
  const label = status === 'partial' ? t.partialData : t.collectionLoss
  return <>
    {quiet && status === 'empty' && <small>{t.historyEmpty}</small>}
    {quiet && status === 'partial' && <small>{t.noIncidents}</small>}
    <SampleDetails label={label}>
      {[...gaps].map(gap => <span key={gap}>
        {gap === 'collection' ? t.minutesCollected(observation.collected, observation.expected) : t.incidentGaps[gap]}
      </span>)}
      {!!reportedBatchDrops && <span>{t.droppedBatches(reportedBatchDrops)}</span>}
    </SampleDetails>
  </>
}

export function HourlyIncidents({ history, inspect }: {
  history: HistoryResource; inspect: (target: Inspection) => void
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
      {!error && (data ? <Coverage data={data} /> :
        <small role="status"><Icon name="loader" size={15} />{t.historyLoading}</small>)}
      {error && data && <small className="incident-gap">{t.lastHistory} <DateStamp millis={data.receivedAt} /></small>}
    </div>
    <ReadError error={error} retry={refresh} />
    {data && <HistoryHighlights data={data} jump={inspect} />}
  </section>
}
