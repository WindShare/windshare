import { useMemo } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { trendFormat } from '../trends/format'
import { GapLinks } from '../trends/collection/gaps'
import type { Inspection } from '../trends/selection'
import { incidentCoverage } from '../trends/series'
import { HistoryHighlights } from '../trends/summary'
import type { HistoryData, HistoryResource } from '../trends/use-history'

function Coverage({ data, inspect }: { data: HistoryData; inspect: (target: Inspection) => void }) {
  const t = useCopy(networkCopy)
  const coverage = incidentCoverage(data.series.points)
  if (coverage === 'empty') return <small>{t.historyEmpty}</small>
  if (coverage === 'partial') return <small>{data.highlights.length ? t.incompleteHistory : t.noSampledIncidents}</small>
  if (coverage === 'unknown' || coverage === 'lost') return <GapLinks data={data} inspect={inspect} />
  if (data.highlights.length) return null
  return <small className="incident-clear"><Icon name="check" size={16} />{t.noIncidents}</small>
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
      {!error && (data ? <Coverage data={data} inspect={inspect} /> :
        <small role="status"><Icon name="loader" size={15} />{t.historyLoading}</small>)}
      {error && data && <small className="incident-gap">{t.lastHistory} <DateStamp millis={data.receivedAt} /></small>}
    </div>
    <ReadError error={error} retry={refresh} />
    {data && <HistoryHighlights data={data} jump={inspect} />}
  </section>
}
