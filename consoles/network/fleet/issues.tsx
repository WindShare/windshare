import { Icon } from '../../ui/Icon'
import { Badge } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { LoadInterval } from '../model'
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

export function CurrentIssues({ summary }: { summary: FleetSummary }) {
  const t = useCopy(networkCopy)
  const { counts, rows } = summary
  const active = nodeIssues.filter(issue => counts[issue] > 0)
  if (!active.length) return null
  return <nav className="current-issues" aria-label={t.filterNodes}>
    <span>{t.nodeStatus}</span>
    {active.map(issue => {
      const only = counts[issue] === 1 ? rows.find(row => row.issues.includes(issue))?.node.spec : undefined
      return <a key={issue} href={only ? nodeHref(only.node_key, issue) : nodesHref(issue)}>
        <Badge tone={issueTones[issue]}>{t[issue]} · <strong>{only?.alias ?? t.affectedNodes(counts[issue])}</strong>
          <Icon name="right" size={14} /></Badge>
      </a>
    })}
  </nav>
}
