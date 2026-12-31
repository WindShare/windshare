import { useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy, useLocale } from '../../ui/use-locale'
import { NodeIssueLink } from '../fleet/issues'
import { networkCopy } from '../locales'
import { SampleDetails } from '../trends/SampleDetails'
import { activityDuration } from '../trends/format'
import { peakPeriod } from '../trends/highlights'
import type { FleetTrendNavigation } from './navigation'
import { ApiRequests } from '../trends/services'
import type { CurrentHealth, OperationError } from './health'
import { AdmissionRatio } from './zone-coverage'
import './health.css'

type InspectError = FleetTrendNavigation['inspectError']

// Leave room for the four live metrics even when multiple services fail together.
const VISIBLE_ISSUES = 4

function ErrorEvidence({ error }: { error: OperationError }) {
  const t = useCopy(networkCopy)
  return <span className="error-evidence">
    {t.errorEvents(error.count)} · {t.lastOperationError(error.minutesAgo)}
    {error.subsequent_successes > 0 && <> · <span>{t.laterSuccesses(error.subsequent_successes)}</span></>}
  </span>
}

function CurrentIssues({ issues, inspect }: { issues: CurrentHealth['issues']; inspect: InspectError }) {
  const t = useCopy(networkCopy)
  const [expanded, setExpanded] = useState(false)
  const visible = expanded ? issues : issues.slice(0, VISIBLE_ISSUES)
  const overflow = issues.length - VISIBLE_ISSUES
  return <>
    <div className="health-issues">
      {visible.map(issue => {
        if (issue.kind === 'node') return <NodeIssueLink key={issue.reason} reason={issue.reason} affected={issue.affected} />
        const { error } = issue
        return <button type="button" key={error.operation} className="health-issue" data-tone="danger" onClick={() => inspect(error)}>
          <span>
            <strong>{t.apiOperations[error.operation]}</strong>
            <ErrorEvidence error={error} />
          </span>
          <Icon name="right" size={15} />
        </button>
      })}
    </div>
    {overflow > 0 && <button type="button" className="quiet health-more" aria-expanded={expanded}
      onClick={() => setExpanded(!expanded)}>
      {expanded ? t.fewerIncidents : t.moreIncidents(overflow)} <Icon name="down" size={15} />
    </button>}
  </>
}

export function HealthSummary({ health, inspectError, children }: {
  health: CurrentHealth; inspectError: InspectError; children: ReactNode
}) {
  const t = useCopy(networkCopy)
  const { status, observation, regions, issues } = health
  return <div className="health-summary">
    <div className="health-heading">
      <div className="health-verdict" role="status">
        {status && <strong className="health-state" data-tone={status}>
          {status === 'success' && health.scope === 'nodes' ? t.nodesHealthy : t.networkHealth[status]}
        </strong>}
        {observation && <span className={status ? 'health-caveat' : 'health-state'}>{t.observation[observation]}</span>}
      </div>
      {regions.length > 0 && <div className="health-regions" title={t.admissionScope}>
        <span>{t.admittingRelays}</span>
        {regions.map(({ zone, primary }) =>
          <span key={zone} data-gap={!primary.confirmed} title={!primary.confirmed ? t.noPrimaryConfirmed : undefined}>
            {!primary.confirmed && <Icon name="alert" size={14} />}{' '}
            {t.zones[zone]} <strong>{primary.total ? <AdmissionRatio counts={primary} /> : t.canaryOnly}</strong>
          </span>)}
      </div>}
    </div>
    {children}
    {issues.length > 0 && <CurrentIssues issues={issues} inspect={inspectError} />}
  </div>
}

function MetricCoverage({ coverage }: { coverage: CurrentHealth['coverage'] }) {
  const t = useCopy(networkCopy)
  const { complete, refusalSamples, relays, reporting, sampled } = coverage
  const notes = []
  if (reporting < relays) notes.push(t.relayCoverage(reporting, relays))
  if (sampled < reporting) notes.push(t.egressCoverage(sampled, relays))
  if (refusalSamples < sampled) notes.push(t.refusalCoverage(refusalSamples, relays))
  if (complete && !notes.length) return null
  if (complete && notes.length === 1) return <span>{notes[0]}</span>
  return <SampleDetails label={t.partialNodeData}>
    {!complete && <a href="#nodes">{t.loadedOnly} <Icon name="right" size={14} /></a>}
    {notes.map(note => <span key={note}>{note}</span>)}
  </SampleDetails>
}

function PastErrors({ errors, inspect }: { errors: OperationError[]; inspect: InspectError }) {
  const t = useCopy(networkCopy)
  const [expanded, setExpanded] = useState(false)
  const [mostFrequent] = errors
  return <>
    <button type="button" className="quiet health-more" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
      <span>
        <span>{t.pastApiErrors(errors.length)}</span>
        {mostFrequent.count > 1 && <strong>{t.apiOperations[mostFrequent.operation]} {t.errorEvents(mostFrequent.count)}</strong>}
      </span>
      <Icon name="down" size={15} />
    </button>
    {expanded && <div className="past-errors">
      {errors.map(error => <button type="button" className="quiet" key={error.operation} onClick={() => inspect(error)}>
        <span>
          <strong>{t.apiOperations[error.operation]}</strong>
          <ErrorEvidence error={error} />
        </span>
        <Icon name="right" size={15} />
      </button>)}
    </div>}
  </>
}

export function SnapshotActivity({ health, trends }: {
  health: CurrentHealth; trends: FleetTrendNavigation
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { api, coverage, observation, pastErrors } = health
  const { activity, series, inspectLive, inspectError, inspectRefusal } = trends
  const refusal = observation !== 'stale' && peakPeriod(series.points, 'refusals')
  const traffic = activity.total.requests ? <ApiRequests traffic={api} /> : t.noSample
  return <div className="snapshot-activity">
    {observation !== 'stale' && <MetricCoverage coverage={coverage} />}
    {refusal && <button type="button" className="quiet recent-refusals" onClick={() => inspectRefusal(refusal.start)}>
      {t.admissionRefusals} · {activityDuration(activity, locale)} · {t.peakPeriod} {refusal.values.refusals?.toLocaleString(locale)}
      <Icon name="right" size={15} />
    </button>}
    <button type="button" className="quiet health-api" onClick={() => inspectLive('service')}>
      <span>{t.apiRequests} · {activityDuration(activity, locale)}</span>
      {observation === 'stale' ? <strong>{t.apiStale}</strong> : traffic}
      <Icon name="right" size={15} />
    </button>
    {pastErrors.length > 0 && <PastErrors errors={pastErrors} inspect={inspectError} />}
  </div>
}
