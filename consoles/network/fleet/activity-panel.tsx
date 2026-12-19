import { useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity } from '../model'
import { ActivityTrends } from './activity-trends'

const SECONDS_PER_MINUTE = 60

interface PanelProps {
  activity: Activity
  kind: 'relay' | 'service'
  hasSamples: boolean
  summary: ReactNode
  children: ReactNode
}

export function ActivityPanel({ activity, kind, hasSamples, summary, children }: PanelProps) {
  const t = useCopy(networkCopy)
  const [expanded, setExpanded] = useState(false)
  const { window_seconds, covered_seconds } = activity
  const coverage = covered_seconds < window_seconds
    ? t.sinceStart(Math.floor(covered_seconds / SECONDS_PER_MINUTE), covered_seconds % SECONDS_PER_MINUTE)
    : t.activityWindow(window_seconds / SECONDS_PER_MINUTE)
  const title = kind === 'relay' ? t.relayTrends : t.serviceActivity
  return <details className={`fleet-breakdown ${kind}-trends`} onToggle={event => setExpanded(event.currentTarget.open)}>
    <summary>
      <span className="breakdown-title"><strong>{title}</strong> {coverage}</span>
      {summary}
      <Icon name="down" size={16} />
    </summary>
    {expanded && <div className="breakdown-body">
      {hasSamples && <ActivityTrends kind={kind} minutes={activity.minutes} />}
      {children}
    </div>}
  </details>
}
