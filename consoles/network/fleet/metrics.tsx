import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { BITS_PER_MEGABIT, type FleetSummary, type RelayEgress } from './health'

const MEGABITS_PER_GIGABIT = 1_000
const RATE_SIGNIFICANT_DIGITS = 3
const MIN_VISIBLE_RATE = 0.01

function formatRate(value: number, locale: string) {
  // Small control frames must remain distinguishable from a fully idle relay.
  if (value > 0 && value < MIN_VISIBLE_RATE) return '<' + MIN_VISIBLE_RATE.toLocaleString(locale)
  return Number(value.toPrecision(RATE_SIGNIFICANT_DIGITS)).toLocaleString(locale)
}

export function MissingMetric({ label }: { label: string }) {
  return <span title={label}><span aria-hidden="true">—</span><span className="sr-only">{label}</span></span>
}

export function FleetEgress({ bandwidth }: { bandwidth: FleetSummary['bandwidth'] }) {
  const { locale } = useLocale()
  if (!bandwidth) return <MissingMetric label={networkCopy[locale].noEgressData} />
  const mbps = bandwidth.bps / BITS_PER_MEGABIT
  const gigabits = mbps >= MEGABITS_PER_GIGABIT
  const value = gigabits ? mbps / MEGABITS_PER_GIGABIT : mbps
  return <>{formatRate(value, locale)} <span className="egress-unit">{gigabits ? 'Gbps' : 'Mbps'}</span></>
}

export function NodeEgress({ egress }: { egress: RelayEgress | null }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (!egress) return <MissingMetric label={t.noEgressData} />
  const { bps, capacityMbps, utilization } = egress
  const percent = utilization * 100
  const usage = percent > 0 && percent < 1 ? '<1%' : Math.round(percent).toLocaleString(locale) + '%'
  return <div className="node-egress">
    {formatRate(bps / BITS_PER_MEGABIT, locale)} <span>/ {t.mbpsValue(capacityMbps)}</span>
    <small title={t.capacityUsed}>
      <svg aria-hidden="true"><rect width={Math.min(percent, 100) + '%'} height="100%" /></svg>
      <span className="sr-only">{t.capacityUsed} </span>{usage}
    </small>
  </div>
}
