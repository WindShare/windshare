import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useAction, useResource } from '../ui/activity'
import { Icon } from '../ui/Icon'
import { BackLink, Badge, Bytes, DateStamp, EmptyState, Notice, ReadError } from '../ui/layout'
import { message } from '../ui/locale'
import { sharedCopy } from '../ui/locales'
import { useCopy, useLocale } from '../ui/use-locale'
import { ValidatedForm } from '../ui/ValidatedForm'
import type { AuthorityClient } from './api'
import { accountFromFragment, decode, directlyRestricted, encode } from './identity'
import { networkCopy } from './locales'
import { identityErrors } from './locales/identity'
import type { AccountDetails, AccountPage, Restrictions, Snapshot } from './model'
import { useListNavigation } from './list-navigation'
import { DirectRestriction, type AccessProps } from './restrictions'

const DAY_MS = 86_400_000
const SECONDS_PER_MINUTE = 60
const SECONDS_PER_HOUR = 60 * SECONDS_PER_MINUTE

function utcDate(day: number) {
  return new Date(day * DAY_MS).toISOString().slice(0, 10)
}

function PriorityTime({ seconds }: { seconds: number }) {
  const { locale } = useLocale()
  const hours = Math.floor(seconds / SECONDS_PER_HOUR)
  const minutes = Math.floor((seconds % SECONDS_PER_HOUR) / SECONDS_PER_MINUTE)
  const remainder = seconds % SECONDS_PER_MINUTE
  const format = (value: number, unit: 'hour' | 'minute' | 'second') =>
    new Intl.NumberFormat(locale, { style: 'unit', unit, unitDisplay: 'short' }).format(value)
  return <>{[
    hours > 0 && format(hours, 'hour'),
    minutes > 0 && format(minutes, 'minute'),
    (remainder > 0 || (hours === 0 && minutes === 0)) && format(remainder, 'second'),
  ].filter(Boolean).join(' ')}</>
}

function AccountOverview({ snapshot }: { snapshot: Snapshot }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const metrics = [
    { icon: 'user', label: t.registeredAccounts, value: snapshot.account_count.toLocaleString(locale) },
    { icon: 'clock', label: t.dailyAllowance, value: <Bytes value={snapshot.settings.daily_bytes} /> },
    { icon: 'shield', label: t.restrictedAccounts, value: snapshot.restrictions.accounts.length.toLocaleString(locale) },
  ] as const
  return <dl className="panel node-overview">{metrics.map(metric => <div key={metric.icon}>
    <dt><span className="metric-icon"><Icon name={metric.icon} /></span>{metric.label}</dt><dd>{metric.value}</dd>
  </div>)}</dl>
}

function AccountLookup({ api, leaving, visible }: { api: AuthorityClient; leaving: () => void; visible: boolean }) {
  const t = useCopy(networkCopy)
  const action = useAction()
  const [missing, setMissing] = useState<string | null>(null)
  const unknownId = missing === null ? null : decode(missing, 'account')
  const active = useRef<AbortController | null>(null)
  useEffect(() => () => active.current?.abort(), [visible])
  return <ValidatedForm className="panel padded stack" onSubmit={event => {
    event.preventDefault()
    const query = String(new FormData(event.currentTarget).get('query')).trim()
    setMissing(null)
    const route = location.hash
    void action.run(async () => {
      const controller = new AbortController()
      active.current = controller
      const account = await api.lookupAccount(query, controller.signal)
      if (controller.signal.aborted || location.hash !== route) return
      if (!account) { setMissing(query); return }
      leaving()
      location.hash = 'account/' + encode(account.id)
    })
  }}>
    <div className="field"><label htmlFor="account-query">{t.queryAccount}</label>
      <div className="account-search"><input name="query" id="account-query" required disabled={action.busy}
        autoCapitalize="none" spellCheck={false} onChange={() => setMissing(null)} /><button disabled={action.busy}>
        <Icon name={action.busy ? 'loader' : 'search'} size={16} />{t.lookupAccount}</button></div></div>
    <Notice feedback={missing === null ? action.feedback : { kind: 'error', message: message(networkCopy, 'accountNotFound') }} />
    {unknownId && <a href={'#account/' + encode(unknownId)} onClick={leaving}>{t.manageIdRestriction}</a>}
  </ValidatedForm>
}

function AccountsTable({ page, settings, restrictions, leaving }: { page: AccountPage; settings: Snapshot['settings']; restrictions: Restrictions; leaving: () => void }) {
  const t = useCopy(networkCopy)
  const restricted = new Set(restrictions.accounts.map(encode))
  const usage = t.relayed + ' · ' + utcDate(page.today_day) + ' UTC'
  return <div className="table-wrap panel" role="region" aria-label={t.registeredAccounts} tabIndex={0}>
    <table><caption className="sr-only">{t.registeredAccounts}</caption>
      <thead><tr>{[t.account, t.registeredAt, usage, t.priorityTime, t.status].map(label => <th key={label} scope="col">{label}</th>)}</tr></thead>
      <tbody>{page.entries.map(entry => {
        const id = encode(entry.id)
        const name = entry.username || entry.nickname
        const blocked = restricted.has(id)
        return <tr key={id}><th scope="row"><a href={'#account/' + id} className="node-link" title={id} onClick={leaving}>
          {name ? <span>{name}<small><code>{id.slice(0, 10)}…</code></small></span> : <code>{id}</code>}</a></th>
          <td data-label={t.registeredAt}><DateStamp millis={entry.created_at * 1000} /></td>
          <td data-label={usage}><div><Bytes value={entry.today_bytes} /> / <Bytes value={settings.daily_bytes} />
            {entry.today_bytes >= settings.daily_bytes && <small><Badge tone="warning">{t.exhausted}</Badge></small>}</div></td>
          <td data-label={t.priorityTime}><div><PriorityTime seconds={entry.today_priority_seconds} /> / <PriorityTime seconds={settings.daily_priority_seconds} /></div></td>
          <td data-label={t.status}><div><Badge tone={blocked ? 'warning' : 'good'}>{blocked ? t.restricted : t.normal}</Badge></div></td>
        </tr>
      })}</tbody>
    </table></div>
}

function AccountList({ api, snapshot, leaving, visible }: { api: AuthorityClient; snapshot: Snapshot; leaving: () => void; visible: boolean }) {
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  const list = useResource(api.accounts)
  const page = list.value
  const lastVisit = useRef<number | null>(null)
  const reload = list.reload
  useEffect(() => {
    if (!visible) return
    const day = Math.floor(Date.now() / DAY_MS)
    if (lastVisit.current !== null && day !== lastVisit.current) reload()
    lastVisit.current = day
  }, [visible, reload])
  function loadMore() {
    const cursor = page?.next_cursor
    if (!cursor) return
    list.extend(async signal => {
      const next = await api.accounts(signal, cursor)
      // A single "today" column cannot mix measurements from different UTC days.
      return next.today_day === page.today_day ? next : api.accounts(signal)
    }, (previous, next) => previous.today_day === next.today_day
      ? { ...next, entries: [...previous.entries, ...next.entries] } : next)
  }
  return <div className="view"><h1>{t.accounts}</h1><AccountOverview snapshot={snapshot} /><AccountLookup api={api} visible={visible} leaving={leaving} />
    <ReadError error={list.error} retry={list.retry} />
    {!page && list.busy && <p className="resource-loading" role="status"><Icon name="loader" />{t.loadingAccounts}</p>}
    {page && (page.entries.length ? <AccountsTable page={page} settings={snapshot.settings} restrictions={snapshot.restrictions} leaving={leaving} />
      : <div className="panel"><EmptyState icon="user" title={t.noAccounts} /></div>)}
    {page?.next_cursor && <div className="actions"><button className="secondary" disabled={list.busy}
      onClick={loadMore}>{list.busy ? shared.loadingMore : shared.loadMore}</button></div>}
  </div>
}

function Usage({ account }: { account: AccountDetails }) {
  const t = useCopy(networkCopy)
  return <section className="panel padded"><div className="section-title"><h2>{t.dailyUsage}</h2>
    <small>{utcDate(account.today_day)} UTC</small></div>
    <dl className="facts"><dt>{t.used}</dt><dd><Bytes value={account.today_bytes} /></dd>
      <dt>{t.dailyLimit}</dt><dd><Bytes value={account.daily_limit_bytes} /></dd>
      <dt>{t.remaining}</dt><dd><Bytes value={account.remaining_bytes} /></dd>
      <dt>{t.priorityTime}</dt><dd><PriorityTime seconds={account.today_priority_seconds} /> / <PriorityTime seconds={account.daily_priority_seconds} /></dd></dl>
    {account.recent_usage.length === 0 ? <p>{t.noUsage}</p> : <dl className="usage-days">{account.recent_usage.map(({ day, bytes, priority_seconds }) =>
      <div key={day}><dt><time dateTime={utcDate(day)}>{utcDate(day)} UTC</time></dt><dd><Bytes value={bytes} /> · {t.priorityTimeShort} <PriorityTime seconds={priority_seconds} /></dd></div>)}</dl>}
    {account.has_older_usage && <p>{t.recentUsageLimit}</p>}
  </section>
}

function AccountDetail({ id, refresh, ...access }: AccessProps & { id: string; refresh: () => void }) {
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  const invalid = useCopy(identityErrors)
  const { api } = access
  const bytes = useMemo(() => accountFromFragment(id), [id])
  const read = useCallback((signal: AbortSignal) => bytes ? api.account(bytes, signal) : Promise.resolve(null), [api, bytes])
  const resource = useResource(read)
  const account = resource.value
  const stale = !!account && account.restriction_version > access.restrictions.version
  useEffect(() => { if (stale) refresh() }, [stale, refresh])
  const blocked = account && account.restriction_version >= access.restrictions.version ? account.restricted
    : !!bytes && directlyRestricted(access.restrictions, { kind: 'account', id: bytes })
  return <div className="view"><BackLink href="#accounts">{t.backToAccounts}</BackLink>
    <h1>{account?.username || account?.nickname || t.accountDetails}</h1>
    <ReadError error={resource.error} retry={resource.retry} />
    {resource.busy && !account && <p className="resource-loading" role="status"><Icon name="loader" />{t.loadingAccount}</p>}
    {account === null && <section className="panel padded"><h2>{bytes ? t.accountNotFound : invalid.account}</h2>
      {bytes && <><code>{encode(bytes)}</code><DirectRestriction {...access} blocked={blocked} target={{ kind: 'account', id: bytes }} /></>}</section>}
    {account && <div className="node-detail-grid"><section className="panel padded"><h2>{t.profile}</h2>
      <dl className="facts"><dt>{t.accountId}</dt><dd><code>{encode(account.id)}</code></dd>
        <dt>{shared.username}</dt><dd>{account.username ?? '—'}</dd><dt>{t.nickname}</dt><dd>{account.nickname ?? '—'}</dd>
        <dt>{t.verifiedEmail}</dt><dd>{account.email ?? '—'}</dd><dt>{t.passwordSet}</dt><dd>{account.has_password ? t.yes : t.no}</dd>
        <dt>{t.registeredAt}</dt><dd><DateStamp millis={account.created_at * 1000} /></dd>
        <dt>{t.entitlementVersion}</dt><dd>{account.entitlement_version}</dd></dl>
      <DirectRestriction {...access} blocked={blocked} target={{ kind: 'account', id: account.id }} /></section>
      <Usage account={account} /></div>}
  </div>
}

export function Accounts({ selectedId, revision, refresh, snapshot, ...access }: AccessProps & {
  selectedId?: string; revision: { list: number; detail: number }; refresh: () => void; snapshot: Snapshot
}) {
  const { visitedList, leaving } = useListNavigation(selectedId === undefined)
  return <>
    {selectedId !== undefined && <AccountDetail key={selectedId + ':' + revision.detail} {...access} id={selectedId} refresh={refresh} />}
    {visitedList && <div hidden={selectedId !== undefined}><AccountList key={revision.list} visible={selectedId === undefined} api={access.api} snapshot={snapshot} leaving={leaving} /></div>}
  </>
}
