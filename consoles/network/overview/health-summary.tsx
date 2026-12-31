import { Icon } from '../../ui/Icon'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { activityDuration } from '../trends/format'
import type { Activity } from '../trends/model'
import type { CurrentHealth } from './health'
import { AdmissionRatio } from './zone-coverage'

export function HealthSummary({ health, activity, inspectApi }: {
  health: CurrentHealth; activity: Activity; inspectApi: () => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { status, regions, api } = health
  const { server_errors, rate_limited } = activity.total

  return <div className="health-summary">
    <strong className="health-state" data-status={status} role="status">{t.networkHealth[status]}</strong>
    {regions.length > 0 && <div className="health-regions" title={t.admissionScope}>
      <span>{t.admittingRelays}</span>
      {regions.map(({ zone, primary }) =>
        <span key={zone} data-gap={!primary.confirmed} title={!primary.confirmed ? t.noPrimaryConfirmed : undefined}>
          {!primary.confirmed && <Icon name="alert" size={14} />}{' '}
          {t.zones[zone]} <strong>{primary.total ? <AdmissionRatio counts={primary} /> : t.canaryOnly}</strong>
        </span>)}
    </div>}
    <button type="button" className="quiet health-api" onClick={inspectApi}>
      <span>API · {activityDuration(activity, locale)}</span>
      {api === 'incidents' ? <>
        {server_errors > 0 && <strong className="health-errors">{t.serverErrors} {server_errors.toLocaleString(locale)}</strong>}
        {rate_limited > 0 && <strong className="health-limited">{t.limited} {rate_limited.toLocaleString(locale)}</strong>}
      </> : <strong>{t.apiHealth[api]}</strong>}
      <Icon name="right" size={15} />
    </button>
  </div>
}
