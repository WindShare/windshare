import type { ReactNode } from 'react'
import { Icon } from '../../ui/Icon'
import { DateStamp, Notice } from '../../ui/layout'
import { message } from '../../ui/locale'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { Fleet } from './use-fleet'

export function StaleSnapshot() {
  return <Notice feedback={{ kind: 'warning', message: message(networkCopy, 'snapshotStale') }} />
}

export function FleetTitle({ fleet, title, children }: { fleet: Fleet; title: string; children?: ReactNode }) {
  const t = useCopy(networkCopy)
  const { cache, error } = fleet
  return <>
    <div className="page-title fleet-title">
      <div className="fleet-heading">
        <h1 id="node-heading">{title}</h1>
        <small>{cache.invalidated && !error ? <span role="status">{t.updatingNodes}</span>
          : <>{t.snapshotReceived} <DateStamp millis={cache.list.receivedAt} seconds /></>}</small>
      </div>
      {children}
    </div>
    {error && <StaleSnapshot />}
  </>
}

export function EnrollLink() {
  const t = useCopy(networkCopy)
  return <a className="button" href="#enroll"><Icon name="plus" size={17} />{t.enroll}</a>
}
