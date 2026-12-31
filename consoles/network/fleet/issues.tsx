import { Icon } from '../../ui/Icon'
import { Badge } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { LoadInterval, NodeSpec } from '../model'
import { nodeHref, nodesHref } from '../navigation/routes'
import { nodeIssues, type FleetSummary, type NodeIssue } from './health'

const issueTones = {
  heartbeatOverdue: 'danger',
  highEgress: 'warning',
  connectionPressure: 'warning',
  recentRefusals: 'warning',
  awaitingReport: 'neutral',
  policySyncPending: 'info',
} as const satisfies Record<NodeIssue, string>

export function NodeIssues({ issues, interval }: { issues: NodeIssue[]; interval?: LoadInterval }) {
  const t = useCopy(networkCopy)
  if (!issues.length) return null
  const refusals = interval && (interval.admission_refusals > 0
    ? t.intervalRefusals(interval.admission_refusals, interval.seconds)
    : t.connectionRefusalsIn(interval.seconds))
  return <span className="node-issues">{issues.map(issue =>
    <Badge key={issue} tone={issueTones[issue]}>{issue === 'recentRefusals' && refusals ? refusals : t[issue]}</Badge>)}</span>
}

export function NodeFilters({ summary, selected }: { summary: FleetSummary; selected: NodeIssue | null }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const issues = nodeIssues.filter(issue => issue === selected || summary.counts[issue] > 0)
  if (!issues.length) return null
  return <nav className="node-filters" aria-label={t.filterNodes}>
    <a href="#nodes" aria-current={selected === null ? 'page' : undefined}>
      {t.allNodes} <span>{summary.rows.length.toLocaleString(locale)}</span>
    </a>
    {issues.map(issue => <a key={issue} data-tone={issueTones[issue]} href={nodesHref(issue)}
      aria-current={selected === issue ? 'page' : undefined}>
      {t[issue]} <span>{summary.counts[issue].toLocaleString(locale)}</span>
    </a>)}
  </nav>
}

export function NodeIssueLink({ reason, affected }: { reason: NodeIssue; affected: NodeSpec | number }) {
  const t = useCopy(networkCopy)
  const group = typeof affected === 'number'
  return <a className="button health-issue" data-tone={issueTones[reason]}
    href={group ? nodesHref(reason) : nodeHref(affected.node_key, reason)}>
    <span><strong>{group ? t.affectedNodes(affected) : affected.alias}</strong> <span>{t[reason]}</span></span>
    <Icon name="right" size={15} />
  </a>
}
