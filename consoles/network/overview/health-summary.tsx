import { Icon } from '../../ui/Icon'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { activityDuration } from '../trends/format'
import type { Activity } from '../trends/model'
import { ApiRequests } from '../trends/services'
import type { CurrentHealth } from './health'
import { AdmissionRatio } from './zone-coverage'

const tones = {
  normal: 'success', idle: 'success', expired: 'error', noPrimary: 'error',
  apiErrors: 'error', clientErrors: 'error', reportErrors: 'error',
  delivery: 'warning', expiring: 'warning', stale: 'warning', overdue: 'warning', pressure: 'warning', highEgress: 'warning',
  refusals: 'neutral', syncing: 'neutral', publishing: 'neutral', incomplete: 'neutral', noRelays: 'neutral',
} satisfies Record<CurrentHealth['status'], string>

export function HealthSummary({ health, activity, inspectApi }: {
  health: CurrentHealth; activity: Activity; inspectApi: () => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { status, regions, api } = health

  return <div className="health-summary">
    <strong className="health-state" data-tone={tones[status]} role="status">{t.networkHealth[status]}</strong>
    {regions.length > 0 && <div className="health-regions" title={t.admissionScope}>
      <span>{t.admittingRelays}</span>
      {regions.map(({ zone, primary }) =>
        <span key={zone} data-gap={!primary.confirmed} title={!primary.confirmed ? t.noPrimaryConfirmed : undefined}>
          {!primary.confirmed && <Icon name="alert" size={14} />}{' '}
          {t.zones[zone]} <strong>{primary.total ? <AdmissionRatio counts={primary} /> : t.canaryOnly}</strong>
        </span>)}
    </div>}
    <button type="button" className="quiet health-api" onClick={inspectApi}>
      <span>{t.apiRequests} · {activityDuration(activity, locale)}</span>
      {status === 'stale' ? <strong>{t.apiStale}</strong> : <ApiRequests traffic={api} />}
      <Icon name="right" size={15} />
    </button>
  </div>
}
