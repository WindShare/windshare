import { nodeIssues, type NodeIssue } from '../fleet/health'

export const trendsFragment = 'overview/trends'

function nodeFilter(value?: string) {
  return nodeIssues.find(issue => issue === value) ?? null
}

export function nodesHref(issue: NodeIssue | null) {
  return issue ? '#nodes/' + issue : '#nodes'
}

export function nodeHref(id: string, issue: NodeIssue | null) {
  return '#node/' + id + (issue ? '/' + issue : '')
}

export function workspaceRoute(fragment: string) {
  const [page, id = '', source] = fragment.split('/')
  // A detail retains the list filter in its link, independently of browser history.
  switch (page) {
    case 'nodes': return { section: 'nodes', fleetView: 'list', filter: nodeFilter(id) } as const
    case 'node': return { section: 'nodes', fleetView: { node: id }, filter: nodeFilter(source) } as const
    case 'enroll': return { section: 'nodes', enroll: true } as const
    case 'account': return { section: 'accounts', id } as const
    case 'accounts': case 'restrictions': case 'policy': case 'community': return { section: page } as const
    default: return { section: 'overview', fleetView: 'list', monitor: fragment === trendsFragment ? 'trends' : 'overview' } as const
  }
}
