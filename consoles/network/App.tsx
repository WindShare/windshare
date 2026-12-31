import { useMemo, useReducer, useState } from 'react'
import { useAction, useResource } from '../ui/activity'
import { FocusPage } from '../ui/FocusPage'
import { ChangePasswordDialog, Login } from '../ui/forms'
import { Icon } from '../ui/Icon'
import { WorkspaceNav } from '../ui/chrome/WorkspaceNav'
import { Frame, Notice, ReadError, SessionWait } from '../ui/layout'
import { message } from '../ui/locale'
import { useCopy } from '../ui/use-locale'
import { sharedCopy } from '../ui/locales'
import { networkCopy } from './locales'
import { usePage } from '../ui/location'
import { AuthorityClient } from './api'
import { EnrollNode } from './onboarding'
import type { Blocks, ReceivedSnapshot } from './model'
import { Nodes } from './nodes'
import { FleetOverview } from './overview'
import { useHistory } from './trends/use-history'
import { workspaceRoute } from './navigation/routes'
import { useFleet } from './fleet/use-fleet'
import { Community } from './community'
import { useCommunity } from './community/use-community'
import { Accounts } from './accounts'
import { BlocksView } from './blocks'
import { usePolicyEditor } from './policy-editor'
import { PolicySettings } from './settings'

type ConsoleResource = ReturnType<typeof useResource<ReceivedSnapshot | null>>

function WorkspaceRefreshAction({ busy, idleLabel, busyLabel, onRefresh }: {
  busy: boolean; idleLabel: string; busyLabel: string; onRefresh: () => Promise<void>
}) {
  const label = busy ? busyLabel : idleLabel
  return <button type="button" className="quiet" onClick={() => { void onRefresh() }} disabled={busy}
    aria-label={label} title={label}>
    <Icon name={busy ? 'loader' : 'refresh'} size={16} /><span className="action-text">{label}</span>
  </button>
}

function newerBlocks(current: Blocks, incoming: Blocks): Blocks {
  return incoming.version > current.version ? incoming : current
}

function Dashboard({ api, snapshot: incoming, resource }: {
  api: AuthorityClient; snapshot: ReceivedSnapshot; resource: ConsoleResource
}) {
  const { busy: refreshing, error, retry, reload: refresh } = resource
  const t = useCopy(networkCopy)
  const route = workspaceRoute(usePage())
  const { section } = route
  // A lookup, a write receipt and a full refresh can arrive in any order. Only the
  // block version orders them, and none of them should cancel an unrelated read.
  const [blocks, acceptBlocks] = useReducer(newerBlocks, incoming.blocks)
  if (incoming.blocks.version > blocks.version) acceptBlocks(incoming.blocks)
  const editor = usePolicyEditor(incoming.settings)
  const [accountRevision, setAccountRevision] = useState({ list: 0, detail: 0 })

  const communityResource = useCommunity(api, section === 'community')
  // Overview and node management share one observation and its refresh deadline.
  const { fleet, detail } = useFleet(api, incoming, route.fleetView)
  // Keep the hourly observation across short visits to node details. Only
  // the overview watches it, independently of the live snapshot's success.
  const hourly = useHistory({ api, range: 'hours' }, section === 'overview')
  const currentFleet = section === 'overview' || section === 'nodes' ? detail ?? fleet : undefined
  const snapshot = { ...incoming, blocks, account_count: fleet.cache.list.account_count }
  const access = { api, blocks, acceptBlocks }

  async function refreshCurrent(): Promise<void> {
    if (section === 'overview') {
      await Promise.all([fleet.refresh(), hourly.refresh()])
      return
    }
    if (currentFleet) return currentFleet.refresh()
    if (section === 'accounts') {
      const key = route.id === undefined ? 'list' : 'detail'
      setAccountRevision(current => ({ ...current, [key]: current[key] + 1 }))
    }
    return refresh()
  }

  let view
  if (section === 'policy') {
    view = <PolicySettings api={api} snapshot={snapshot} editor={editor} refresh={refresh}
      saved={policy => resource.update(current => current && { ...current, ...policy })}
      reviewsSaved={reviews => resource.update(current => current && { ...current, reviews })} />
  } else if (route.enroll) {
    view = <EnrollNode api={api} saved={fleet.enrolled} setup={fleet.cache.list.directory.setup} />
  } else if (section === 'community') {
    view = <Community resource={communityResource} />
  } else if (section === 'accounts') {
    view = <Accounts {...access} snapshot={snapshot} revision={accountRevision} refresh={refresh} selectedId={route.id} />
  } else if (section === 'restrictions') {
    view = <BlocksView {...access} />
  } else if (section === 'nodes') {
    view = <Nodes fleet={fleet} detail={detail} selected={route.filter} />
  } else {
    view = <FleetOverview fleet={fleet} hourly={hourly} />
  }
  const busy = (currentFleet?.refreshing ?? refreshing) || (section === 'overview' && hourly.refreshing)
  const refreshAction = section === 'community'
    ? <WorkspaceRefreshAction busy={communityResource.busy} idleLabel={t.resample} busyLabel={t.sampling} onRefresh={communityResource.reload} />
    : <WorkspaceRefreshAction busy={busy} idleLabel={t.refreshSnapshot} busyLabel={t.refreshing} onRefresh={refreshCurrent} />
  return <div className="workspace">
    <WorkspaceNav label={t.management} destinations={[
      { href: '#overview', label: t.overview, icon: 'network', current: section === 'overview' },
      { href: '#nodes', label: t.nodes, icon: 'server', current: section === 'nodes' },
      { href: '#accounts', label: t.accounts, icon: 'user', current: section === 'accounts' },
      { href: '#restrictions', label: t.restrictions, icon: 'shield', current: section === 'restrictions' },
      { href: '#policy', label: t.policy, icon: 'policy', current: section === 'policy' },
      { href: '#community', label: t.community, icon: 'globe', current: section === 'community' },
    ]} action={refreshAction} />
    <ReadError error={error} retry={retry} />
    {route.enroll && <ReadError error={fleet.error} retry={fleet.refresh} />}
    <Notice feedback={fleet.feedback} />
    {view}
  </div>
}

function ConsoleBody({ api, state, token, expired, clearToken, resetSession }: {
  api: AuthorityClient
  state: ConsoleResource
  token: string | null
  expired: boolean
  clearToken: () => void
  resetSession: () => void
}) {
  const t = useCopy(networkCopy)
  if (state.value === undefined) return <SessionWait error={state.error} retry={state.retry} />
  if (state.value === null) {
    return <Login area={t.administrator} username initialize={!!token} expired={expired} cancelSetup={clearToken}
      submit={async (password, name) => { await api.signIn(name, password, token); resetSession() }} />
  }
  return <Dashboard api={api} snapshot={state.value} resource={state} />
}

function Console({ api, token, expired, clearToken, resetSession }: {
  api: AuthorityClient; token: string | null; expired: boolean; clearToken: () => void; resetSession: () => void
}) {
  const state = useResource(api.snapshot)
  const logout = useAction()
  const [account, setAccount] = useState<'idle' | 'changing_password' | 'password_updated' | 'session_changed'>('idle')
  const t = useCopy(networkCopy)
  const shared = useCopy(sharedCopy)
  // A different tab may have established a new session. Let the operator review it before signing out again.
  if (account === 'session_changed') return <Frame area={t.title}>
    <FocusPage icon="alert" label={t.administrator} title={t.sessionChangedTitle}>
      <button type="button" className="wide" onClick={resetSession}>
        <Icon name="refresh" size={16} />{t.refreshSession}</button>
    </FocusPage>
  </Frame>
  function signOut() {
    setAccount('idle')
    void logout.run(async () => {
      if (await api.signOut() === 'session_changed') setAccount('session_changed')
      else resetSession()
    })
  }
  const tools = state.value && <div className="mast-account">
    <button type="button" className="quiet" aria-label={shared.changePassword} title={shared.changePassword}
      disabled={logout.busy} onClick={() => { logout.clearFeedback(); setAccount('changing_password') }}>
      <Icon name="key" size={16} /><span>{shared.changePassword}</span></button>
    <button type="button" className="quiet" aria-label={shared.signOut} title={shared.signOut} disabled={logout.busy}
      onClick={signOut}>
      <Icon name="logout" size={16} /><span>{shared.signOut}</span></button>
  </div>
  return <Frame area={t.title} tools={tools}>
    <Notice feedback={account === 'password_updated'
      ? { kind: 'success', message: message(sharedCopy, 'passwordUpdated') } : logout.feedback} />
    <ConsoleBody api={api} state={state} token={token} expired={expired} clearToken={clearToken} resetSession={resetSession} />
    {account === 'changing_password' && <ChangePasswordDialog onCancel={() => setAccount('idle')}
      onSubmit={async (current, next) => {
        await api.changePassword(current, next)
        setAccount('password_updated')
      }} />}
  </Frame>
}

export function App({ initialToken }: { initialToken: string | null }) {
  const [epoch, setEpoch] = useState(0)
  const [token, setToken] = useState(initialToken)
  const [sessionExpired, setSessionExpired] = useState(false)
  const api = useMemo(() => new AuthorityClient(() => {
    setSessionExpired(true)
    setEpoch(current => current === epoch ? current + 1 : current)
  }), [epoch])
  return <Console key={epoch} api={api} token={token} expired={sessionExpired} clearToken={() => setToken(null)}
    resetSession={() => { setSessionExpired(false); setToken(null); setEpoch(current => current + 1) }} />
}
