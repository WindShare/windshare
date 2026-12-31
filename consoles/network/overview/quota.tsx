import { useState } from 'react'
import { DateStamp } from '../../ui/layout'
import { useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { useMonitor } from '../fleet/use-monitor'
import { networkCopy } from '../locales'
import type { Quota } from '../trends/model'
import './quota.css'

// Free daily allocations apply to the account, including its other DO namespaces.
// https://developers.cloudflare.com/durable-objects/platform/pricing/
// Analytics counts WebSocket invocations differently from billable requests.
const limits = { writes: 100_000, reads: 5_000_000, duration: 13_000 } as const
const resources = Object.keys(limits) as (keyof typeof limits)[]

function Usage({ api }: { api: AuthorityClient }) {
  const { locale } = useLocale()
  const copy = networkCopy[locale].quota
  const [sample, setSample] = useState<{ data: Quota; receivedAt: number }>()
  const data = sample?.data
  const { error, refresh, refreshing } = useMonitor({
    scope: 'quota', watching: data?.status !== 'unconfigured', receivedAt: sample?.receivedAt ?? null,
    read: async signal => ({ data: await api.quota(signal), receivedAt: Date.now() }),
    accept: setSample,
  })
  if (data?.status === 'unconfigured') return <small>{copy.unconfigured}</small>
  if (error) return <div className="actions" role="status">
    {copy.unavailable}
    <button type="button" className="secondary" disabled={refreshing} onClick={refresh}>{copy.refresh}</button>
  </div>
  if (!data) return <small role="status">{copy.loading}</small>
  const number = new Intl.NumberFormat(locale, { maximumFractionDigits: 1 })
  return <>
    <dl>{resources.map(key => {
      const used = data[key]
      const limit = limits[key]
      const remaining = limit - used
      return <div key={key} data-exceeded={remaining < 0}>
        <dt>{copy[key]}</dt>
        <dd><strong>{number.format(used)}</strong> / {number.format(limit)}</dd>
        <progress max={limit} value={used} aria-label={copy[key]} />
        <small>{remaining < 0 ? copy.excess : copy.remaining} {number.format(Math.abs(remaining))}</small>
      </div>
    })}</dl>
    <small>{copy.invocations} {number.format(data.invocations)} · {copy.source} · <DateStamp millis={data.sampled_at * 1000} /></small>
  </>
}

export function AccountQuota({ api }: { api: AuthorityClient }) {
  const { locale } = useLocale()
  const [open, setOpen] = useState(false)
  return <details className="panel account-quota" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary>{networkCopy[locale].quota.title}</summary>
    {open && <Usage api={api} />}
  </details>
}
