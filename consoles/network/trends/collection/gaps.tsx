import { useMemo } from 'react'
import { Icon } from '../../../ui/Icon'
import { useCopy, useLocale } from '../../../ui/use-locale'
import { SECONDS_PER_MINUTE } from '../../duration'
import { networkCopy } from '../../locales'
import { trendFormat, type TrendFormat } from '../format'
import type { ObservationGap } from './observation'
import type { HistoryData } from '../use-history'
import './gaps.css'

export function GapLinks({ data, inspect }: { data: HistoryData; inspect: (gap: ObservationGap) => void }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { series, summary } = data
  const format = useMemo(() => trendFormat(locale, series.range), [locale, series.range])
  if (!series.gaps?.length && series.range !== 'hours') return null
  return <div className="gap-links">
    {(['lost', 'unknown'] as const).map(kind => {
      const total = summary.apiCoverage[kind]
      if (!total) return null
      const gap = series.gaps?.find(item => item.kind === kind)
      const label = kind === 'lost' ? t.collectionLost(total) : t.collectionUnknown(total)
      const count = <span>{kind === 'lost' && <Icon name="alert" size={15} />}{label}</span>
      if (!gap) return <small key={kind} data-kind={kind}>{count}</small>
      const minutes = (gap.span.end - gap.span.start) / SECONDS_PER_MINUTE
      return <button type="button" className="quiet" data-kind={kind} key={kind} onClick={() => inspect(gap)}>
        {count}
        {minutes < total && <span>{t.longestGap(minutes)}</span>}
        <span>{format.gapRange(gap.span)}&nbsp;UTC <Icon name="right" size={14} /></span>
      </button>
    })}
  </div>
}

export function GapContext({ gap, format, selected, select }: {
  gap: ObservationGap; format: TrendFormat; selected: number; select: (start: number) => void
}) {
  const t = useCopy(networkCopy)
  const { kind, span, before, startPeriod, endPeriod, after } = gap
  const single = startPeriod === endPeriod
  const steps = [
    [before, t.beforeGap], [startPeriod, single ? t.gapPeriod : t.gapStart],
    [single ? undefined : endPeriod, t.gapEnd], [after, t.afterGap],
  ] as const
  return <div className="gap-context">
    <div>
      <strong>{t.gapKind[kind]} · {format.gapRange(span)} UTC</strong>
      <small>{t.gapUncertain}</small>
    </div>
    {(!single || before !== undefined || after !== undefined) && <div className="trend-ranges" role="group" aria-label={t.compareNodes}>
      {steps.map(([start, label]) => start !== undefined &&
        <button type="button" key={start} aria-pressed={selected === start} onClick={() => select(start)}>
          {label}
        </button>)}
    </div>}
  </div>
}
