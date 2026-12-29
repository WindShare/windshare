import { Badge } from '../ui/layout'
import { useCopy } from '../ui/use-locale'
import { networkCopy } from './locales'
import type { NodeBuild } from './model'

const SHORT_COMMIT_LENGTH = 8

type NodeVersionProps = { format: 'short' | 'full' } & (
  | { build: NodeBuild | undefined }
  | { reported: string | undefined }
)

export function NodeVersion(props: NodeVersionProps) {
  const t = useCopy(networkCopy)
  const compact = props.format === 'short'
  const build = 'reported' in props ? props.reported : props.build
  if (!build) return compact ? <span title={t.unreportedVersion}>—</span> : <>{t.unreportedVersion}</>
  if (typeof build === 'string') return <code>{build}</code>

  const title = compact ? build.commit : undefined
  const commit = <code title={title}>{compact ? build.commit.slice(0, SHORT_COMMIT_LENGTH) : build.commit}</code>
  if (build.release) return <><code title={title}>{build.release}</code><small>{commit}</small></>
  return <span className="version-inline">
    {commit}
    {build.dirty && <Badge tone="warning">{t.dirtyBuild}</Badge>}
  </span>
}
