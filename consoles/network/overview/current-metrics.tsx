import type { ReactNode } from 'react'
import { Icon, type IconName } from '../../ui/Icon'
import { useLocale } from '../../ui/use-locale'
import type { FleetSummary } from '../fleet/health'
import { FleetEgress, MissingMetric } from '../fleet/metrics'
import { networkCopy } from '../locales'
import { Sparkline } from '../trends/Sparkline'
import { previewSamples } from '../trends/sampling'
import type { FleetTrendNavigation } from '../trends/selection'
import type { LiveRelayMetric } from '../trends/series'
import './current-metrics.css'

type Reading = { metric: LiveRelayMetric; icon: IconName; label: string; scope?: string; value: ReactNode }

function Label({ icon, label, actionable }: { icon: IconName; label: string; actionable: boolean }) {
  return <span className="reading-label">
    <span className="metric-icon"><Icon name={icon} size={17} /></span>
    {label}
    {actionable && <Icon name="right" size={15} />}
  </span>
}

export function CurrentMetrics({ summary, trends }: {
  summary: FleetSummary; trends: Pick<FleetTrendNavigation, 'series' | 'inspectLive'>
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { enabled, fresh, load, intervals } = summary
  const { series, inspectLive } = trends
  const previewLabel = t.minutePreview(series.points.length)
  const missing = <MissingMetric label={t.noRelayData} />
  const readings: Reading[] = [
    { metric: 'sessions', icon: 'network', label: t.activeRelaySessions, value: load ? load.sessions.toLocaleString(locale) : missing },
    { metric: 'egress', icon: 'globe', label: t.relayEgress, scope: t.egressScope, value: <FleetEgress bps={intervals?.bps} /> },
    { metric: 'shares', icon: 'book', label: t.residentShares, scope: t.residentScope,
      value: load ? load.residentShares.toLocaleString(locale) : missing },
  ]
  return <section className="current-metrics" aria-label={t.nodeStatus}>
    <a href="#nodes" title={t.heartbeatScope}>
      <Label icon="server" label={t.healthyHeartbeats} actionable />
      <span className="reading-value">{enabled
        ? <>{fresh.toLocaleString(locale)} <span className="metric-total">/ {enabled.toLocaleString(locale)}</span></>
        : '—'}</span>
      <span className="sr-only">{t.nodes}</span>
    </a>
    {readings.map(({ metric, icon, label, scope, value }) => {
      const preview = previewSamples(series, metric)
      const content = <>
        <Label icon={icon} label={label} actionable={preview.kind !== 'empty'} />
        <span className="reading-body">
          <span className="reading-value">{value}</span>
          {preview.kind === 'collecting' ? <small>{t.collectingMinutes}</small> : <Sparkline preview={preview} />}
        </span>
      </>
      if (preview.kind === 'empty') return <div key={metric} data-metric={metric} title={scope}>{content}</div>
      return <button type="button" key={metric} data-metric={metric} title={[scope, previewLabel].filter(Boolean).join(' ')}
        onClick={() => inspectLive(metric)}>
        {content}<span className="sr-only">{previewLabel}</span>
      </button>
    })}
  </section>
}
