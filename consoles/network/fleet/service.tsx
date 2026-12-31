import { Badge, DateStamp } from '../../ui/layout'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { DirectoryRevision, Publication } from '../model'

export function DirectoryBadges({ head }: { head: DirectoryRevision }) {
  const t = useCopy(networkCopy)
  const label = t.networkDirectory(head.generation, head.serial)
  const delivery = head.kv_delivery
  if (delivery.state === 'delivered') return <Badge>{label}</Badge>
  if (delivery.state === 'unavailable') return <Badge tone="warning">{label} · {t.kvSyncUnavailable}</Badge>
  const failed = delivery.state === 'failed'
  const failures = delivery.mirror_failures
  const exhausted = failures?.fast_retries === 'exhausted'
  return <>
    <Badge tone={failed ? 'warning' : 'neutral'}>{label} · {failed ? t.kvWriteFailed : t.kvWritePending}</Badge>
    {failures && <Badge tone={exhausted ? 'danger' : 'warning'}>
      {t.kvMirrorFailures(failures.consecutive)} · {exhausted ? t.kvRetriesExhausted : t.kvRetryAvailable}
    </Badge>}
  </>
}

export function DirectoryExpiry({ directory }: { directory: Publication }) {
  const t = useCopy(networkCopy)
  if (directory.validity === 'current') return null
  const expired = directory.validity === 'expired'
  return <Badge tone={expired ? 'danger' : 'warning'}>
    {t.directoryVersion(directory.generation, directory.serial)} · {expired ? t.directoryExpired : t.directoryExpires}
    <DateStamp millis={directory.expires * 1000} />
  </Badge>
}

export function DirectoryActivity({ directory, head }: {
  directory: Publication; head: DirectoryRevision
}) {
  const t = useCopy(networkCopy)
  const delivery = head.kv_delivery
  return <div className="activity-directory">
    {directory.validity === 'current' && <span>
      {t.directoryVersion(directory.generation, directory.serial)} · {t.directoryExpires} <DateStamp millis={directory.expires * 1000} />
    </span>}
    {delivery.state === 'delivered' && <span>
      {t.directoryVersion(head.generation, head.serial)} · {t.kvDelivered} <DateStamp millis={delivery.delivered_at_ms} seconds />
    </span>}
  </div>
}
