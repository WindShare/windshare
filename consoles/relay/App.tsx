import { useMemo, useState } from 'react'
import { useAction, useResource, type Feedback } from '../ui/activity'
import { ChangePasswordDialog, Login } from '../ui/forms'
import { FocusPage } from '../ui/FocusPage'
import { Icon } from '../ui/Icon'
import './relay.css'
import { Frame, Notice, SessionWait } from '../ui/layout'
import { message } from '../ui/locale'
import { useCopy } from '../ui/use-locale'
import { sharedCopy } from '../ui/locales'
import { relayCopy } from './locales'
import { usePage } from '../ui/location'
import { RelayClient, type Capabilities } from './api'
import { ContributionPage } from './contribution'
import { Credentials } from './credentials'
import { ServiceKey } from './service-key'
import { NodeSettings } from './settings'
import { useServiceKeyCreation } from './use-service-key-creation'
import { CodeEntry, Pairing } from './pairing'

function hasNodeSettings(capabilities: Capabilities): boolean {
  return Boolean(capabilities.password_change || capabilities.contribution || capabilities.managed_turn)
}

function RelayContent({ api, session, capabilities, page, code, token, expired, clearToken, resetSession, onChangePassword }: {
  api: RelayClient
  session: ReturnType<typeof useResource<Capabilities | 'uninitialized' | null>>
  capabilities: Capabilities | 'uninitialized' | null | undefined
  page: string
  code: string
  token: string | null
  expired: boolean
  clearToken: () => void
  resetSession: () => void
  onChangePassword: () => void
}) {
  const t = useCopy(relayCopy)
  const shared = useCopy(sharedCopy)
  // The signed-in console owns delivery of the key across route changes.
  const keyCreation = useServiceKeyCreation(api)
  if (capabilities === undefined) return <SessionWait error={session.error} retry={session.reload} />
  if (capabilities === 'uninitialized' && !token) {
    return <FocusPage icon="shield" label={t.owner} title={shared.ownerSetupTitle}>
      <p className="lead">{t.initializeAtNode}</p>
    </FocusPage>
  }
  if (capabilities === null || capabilities === 'uninitialized') {
    // Uninitialized nodes have no password yet; offering password sign-in would discard the in-memory setup token.
    const cancelSetup = capabilities === 'uninitialized' ? undefined : clearToken
    return <Login area={code ? t.pairing : t.owner} initialize={!!token} expired={expired} cancelSetup={cancelSetup}
      submit={async password => { await api.signIn(password, token); resetSession() }} />
  }
  if (code) return <Pairing api={api} code={code} capabilities={capabilities} />
  if (page === 'service-key') return <ServiceKey creation={keyCreation} />
  if (page === 'settings/contribution' && capabilities.contribution) return <ContributionPage api={api} />
  if (page === 'settings' && hasNodeSettings(capabilities)) {
    return <NodeSettings api={api} capabilities={capabilities} onChangePassword={onChangePassword} />
  }
  return <div className="workspace">
    <div className="view"><div className="page-title"><h1>{t.access}</h1></div>
      <CodeEntry /><Credentials api={api} capabilities={capabilities} keyPhase={keyCreation.state.phase}
        keyFeedback={keyCreation.feedback} /></div>
  </div>
}

function Console({ api, code, token, expired, clearToken, resetSession }: {
  api: RelayClient; code: string; token: string | null; expired: boolean; clearToken: () => void; resetSession: () => void
}) {
  const session = useResource(api.session)
  const page = usePage()
  const logout = useAction()
  const [changingPassword, setChangingPassword] = useState(false)
  const [passwordNotice, setPasswordNotice] = useState<Feedback | null>(null)
  const t = useCopy(relayCopy)
  const shared = useCopy(sharedCopy)
  const capabilities = session.value
  const signedIn = capabilities && capabilities !== 'uninitialized'
  const settingsAvailable = signedIn && hasNodeSettings(capabilities)
  const inSettings = !code && (page === 'settings' || page === 'settings/contribution')
  const tools = signedIn && <div className="mast-account">
    {settingsAvailable && <a className="button quiet" href={code ? '/#settings' : '#settings'}
      aria-current={inSettings ? 'page' : undefined} aria-label={t.settings} title={t.settings}>
      <Icon name="settings" size={16} /><span>{t.settings}</span></a>}
    <button type="button" className="quiet" aria-label={shared.signOut} title={shared.signOut} disabled={logout.busy}
      onClick={() => { setPasswordNotice(null); void logout.run(async () => { await api.signOut(); resetSession() }) }}>
      <Icon name="logout" size={16} /><span>{shared.signOut}</span></button>
  </div>
  return <Frame area={t.title} tools={tools}>
    <Notice feedback={logout.feedback ?? passwordNotice} />
    <RelayContent api={api} session={session} capabilities={capabilities} page={page} code={code}
      token={token} expired={expired} clearToken={clearToken} resetSession={resetSession}
      onChangePassword={() => { setPasswordNotice(null); setChangingPassword(true) }} />
    {changingPassword && <ChangePasswordDialog onCancel={() => setChangingPassword(false)}
      onSubmit={async (current, next) => {
        await api.changePassword(current, next)
        setChangingPassword(false)
        setPasswordNotice({ kind: 'success', message: message(sharedCopy, 'passwordUpdated') })
      }} />}
  </Frame>
}

export function App({ initialToken, code }: { initialToken: string | null; code: string }) {
  const [epoch, setEpoch] = useState(0)
  const [token, setToken] = useState(initialToken)
  const [sessionExpired, setSessionExpired] = useState(false)
  const api = useMemo(() => new RelayClient(() => {
    setSessionExpired(true)
    setEpoch(current => current === epoch ? current + 1 : current)
  }), [epoch])
  return <Console key={epoch} api={api} code={code} token={token} expired={sessionExpired} clearToken={() => setToken(null)}
    resetSession={() => { setSessionExpired(false); setToken(null); setEpoch(current => current + 1) }} />
}
