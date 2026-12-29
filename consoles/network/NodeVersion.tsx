import { Badge } from '../ui/layout'
import { useCopy } from '../ui/use-locale'
import { networkCopy } from './locales'
import type { NodeBuild } from './model'

const SHORT_COMMIT_LENGTH = 8

export function NodeVersion({ build, format }: { build?: NodeBuild; format: 'short' | 'full' }) {
  const t = useCopy(networkCopy)
  const compact = format === 'short'
  if (!build) return compact ? <span title={t.unreportedVersion}>—</span> : <>{t.unreportedVersion}</>

  const title = compact ? build.commit : undefined
  const commit = <code title={title}>{compact ? build.commit.slice(0, SHORT_COMMIT_LENGTH) : build.commit}</code>
  if (build.release) return <><code title={title}>{build.release}</code><small>{commit}</small></>
  return <span className="version-inline">
    {commit}
    {build.dirty && <Badge tone="warning">{t.dirtyBuild}</Badge>}
  </span>
}
