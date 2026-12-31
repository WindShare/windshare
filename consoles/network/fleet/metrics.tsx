import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { BITS_PER_MEGABIT, HIGH_UTILIZATION, type RelayEgress, type SenderSlots } from './health'
import type { RefusalCount } from './refusals'
import { fleetRate, formatRate } from './egress'

export function MissingMetric({ label }: { label: string }) {
  return <span title={label}><span aria-hidden="true">—</span><span className="sr-only">{label}</span></span>
}

const LEADING_CATEGORIES = 2

export function RefusalBreakdown({ counts, compact }: { counts?: RefusalCount[]; compact?: boolean }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!counts) return <MissingMetric label={t.noRefusalData} />
  const visible = compact ? counts.slice(0, LEADING_CATEGORIES) : counts
  const remaining = counts.length - visible.length
  return <span className="refusal-breakdown" title={t.refusalScope}>
    {visible.map(({ kind, count }) => <span key={kind}>{t.refusalKinds[kind]} {count === null
      ? <MissingMetric label={t.noRefusalData} /> : count.toLocaleString(locale)}</span>)}
    {remaining > 0 && <span>{t.moreRefusalKinds(remaining)}</span>}
  </span>
}

export function SenderUsage({ slots }: { slots: SenderSlots | null }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!slots) return <MissingMetric label={t.noSenderData} />
  return <span className="sender-usage" title={t.senderScope}>
    {slots.in_use.toLocaleString(locale)} <span className="metric-total">/ {slots.limit.toLocaleString(locale)}</span>
  </span>
}

export function FleetEgress({ bps }: { bps?: number }) {
  const { locale } = useLocale()
  if (bps === undefined) return <MissingMetric label={networkCopy[locale].noEgressData} />
  const { value, unit } = fleetRate(bps, locale)
  return <>{value} <span className="egress-unit">{unit}</span></>
}

function capacityUsed(utilization: number, locale: string) {
  const percent = utilization * 100
  if (percent > 0 && percent < 1) return '<1%'
  const rounded = Math.round(percent)
  const aboveThreshold = utilization > HIGH_UTILIZATION && rounded === HIGH_UTILIZATION * 100
  return (aboveThreshold ? '>' : '') + rounded.toLocaleString(locale) + '%'
}

export function NodeEgress({ egress }: { egress: RelayEgress | null }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!egress) return <MissingMetric label={t.noEgressData} />
  const { bps, capacityMbps, utilization } = egress
  const percent = utilization * 100
  return <div className="node-egress">
    {formatRate(bps / BITS_PER_MEGABIT, locale)} <span>/ {t.mbpsValue(capacityMbps)}</span>
    <small title={t.capacityUsed}>
      <svg aria-hidden="true"><rect width={Math.min(percent, 100) + '%'} height="100%" /></svg>
      <span className="sr-only">{t.capacityUsed} </span>{capacityUsed(utilization, locale)}
    </small>
  </div>
}
