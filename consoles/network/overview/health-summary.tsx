import { useState } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { activityDuration } from '../trends/format'
import type { Activity, LastOperationError } from '../trends/model'
import { ApiRequests } from '../trends/services'
import type { CurrentHealth } from './health'
import { AdmissionRatio } from './zone-coverage'

const tones = {
  normal: 'success', idle: 'success', expired: 'error', noPrimary: 'error',
  apiErrors: 'error', apiUnconfirmed: 'warning',
  delivery: 'warning', expiring: 'warning', stale: 'warning', overdue: 'warning', pressure: 'warning', highEgress: 'warning',
  refusals: 'neutral', syncing: 'neutral', publishing: 'neutral', incomplete: 'neutral', noRelays: 'neutral',
} satisfies Record<CurrentHealth['status'], string>

// A widespread outage should leave room for fleet metrics on the first screen.
const VISIBLE_INCIDENTS = 3

function OperationIncidents({ incidents, inspect }: {
  incidents: CurrentHealth['incidents']; inspect: (error: LastOperationError) => void
}) {
  const t = useCopy(networkCopy)
  const [expanded, setExpanded] = useState(false)
  const visible = expanded ? incidents : incidents.slice(0, VISIBLE_INCIDENTS)
  const overflow = incidents.length - VISIBLE_INCIDENTS
  return <div className="health-incidents">
    {visible.map(incident => <button type="button" className="quiet" key={incident.operation}
      data-state={incident.state} onClick={() => inspect(incident)}>
      <span>
        <strong>{t.apiOperations[incident.operation]}</strong>
        <span>{t.lastOperationError(incident.minutesAgo)}</span>
        {incident.subsequent_successes > 0 && <span>{t.laterSuccesses(incident.subsequent_successes)}</span>}
        {incident.state === 'unconfirmed' && <strong>{t.awaitingRecovery}</strong>}
      </span>
      <Icon name="right" size={14} />
    </button>)}
    {overflow > 0 && <button type="button" className="quiet" aria-expanded={expanded}
      onClick={() => setExpanded(!expanded)}>
      {expanded ? t.fewerIncidents : t.moreIncidents(overflow)}
    </button>}
  </div>
}

export function HealthSummary({ health, activity, inspectApi, inspectError }: {
  health: CurrentHealth; activity: Activity; inspectApi: () => void; inspectError: (error: LastOperationError) => void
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
    {incidents.length > 0 && <OperationIncidents incidents={incidents} inspect={inspectError} />}
  </div>
}
