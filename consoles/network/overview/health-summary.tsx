import { Icon } from '../../ui/Icon'
import { useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { activityDuration } from '../trends/format'
import type { Activity, LastServiceError } from '../trends/model'
import { ApiRequests } from '../trends/services'
import type { CurrentHealth } from './health'
import { AdmissionRatio } from './zone-coverage'

const tones = {
  normal: 'success', idle: 'success', expired: 'error', noPrimary: 'error',
  apiErrors: 'error', apiUnconfirmed: 'warning',
  delivery: 'warning', expiring: 'warning', stale: 'warning', overdue: 'warning', pressure: 'warning', highEgress: 'warning',
  refusals: 'neutral', syncing: 'neutral', publishing: 'neutral', incomplete: 'neutral', noRelays: 'neutral',
} satisfies Record<CurrentHealth['status'], string>

export function HealthSummary({ health, activity, inspectApi, inspectError }: {
  health: CurrentHealth; activity: Activity; inspectApi: () => void; inspectError: (error: LastServiceError) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { status, regions, api, incidents } = health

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
    {incidents.length > 0 && <div className="health-incidents">
      {incidents.map(incident => <button type="button" className="quiet" key={incident.service}
        data-state={incident.state} onClick={() => inspectError(incident)}>
        <span>
          <strong>{t.apiGroups[incident.service]}</strong>
          <span>{t.lastServiceError(incident.minutesAgo)}</span>
          {incident.subsequent_successes > 0 && <span>{t.laterSuccesses(incident.subsequent_successes)}</span>}
          {incident.state === 'unconfirmed' && <strong>{t.awaitingRecovery}</strong>}
        </span>
        <Icon name="right" size={14} />
      </button>)}
    </div>}
  </div>
}
