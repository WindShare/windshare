import { useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Activity } from '../model'
import { ActivityTrends, type TrendSource } from './activity-trends'

const SECONDS_PER_MINUTE = 60

type PanelProps = TrendSource & {
  activity: Activity
  hasSamples: boolean
  summary: ReactNode
  children: ReactNode
}

export function ActivityPanel({ activity, hasSamples, summary, children, ...source }: PanelProps) {
  const t = useCopy(networkCopy)
  const { window_seconds, covered_seconds } = activity
  const coverage = covered_seconds < window_seconds
    ? t.sinceStart(Math.floor(covered_seconds / SECONDS_PER_MINUTE), covered_seconds % SECONDS_PER_MINUTE)
    : t.activityWindow(window_seconds / SECONDS_PER_MINUTE)
  const title = source.kind === 'relay' ? t.relayTrends : t.serviceActivity
  const metrics = <span className="activity-summary">{summary}</span>
  return <Breakdown className="live-activity" title={title} coverage={coverage} summary={metrics}>
    {hasSamples && <ActivityTrends {...source} minutes={activity.minutes} />}
    {children}
  </Breakdown>
}

export function Breakdown({ className, title, coverage, summary, children }: {
  className: string; title: string; coverage?: ReactNode; summary: ReactNode; children: ReactNode
}) {
  const [expanded, setExpanded] = useState(false)
  return <details className={`fleet-breakdown ${className}`} onToggle={event => setExpanded(event.currentTarget.open)}>
    <summary>
      <span className="breakdown-title"><strong>{title}</strong> {coverage}</span>
      {summary}
      <Icon name="down" size={16} />
    </summary>
    {expanded && <div className="breakdown-body">{children}</div>}
  </details>
}
