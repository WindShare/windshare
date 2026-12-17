import { useEffect, useRef, useState } from 'react'
import { ValidatedForm } from '../ui/ValidatedForm'
import { useAction } from '../ui/activity'
import { Badge, Notice } from '../ui/layout'
import { Icon } from '../ui/Icon'
import { message, MessageError } from '../ui/locale'
import { useCopy } from '../ui/use-locale'
import { networkCopy } from './locales'
import type { AuthorityClient } from './api'
import { directlyRestricted, encode, requireIdentity } from './identity'
import type { Restrictions, Target } from './model'

export interface AccessProps {
  api: AuthorityClient
  restrictions: Restrictions
  acceptRestrictions: (value: Restrictions) => void
}

export function DirectRestriction({ target, api, acceptRestrictions, blocked }: Pick<AccessProps, 'api' | 'acceptRestrictions'> & { target: Target; blocked: boolean }) {
  const t = useCopy(networkCopy)
  const action = useAction()
  const actionLabel = blocked ? t.removeRestriction : t.restrictRelay
  return <div className="restriction"><div className="setting-row">
    <div><h3>{target.kind === 'account' ? t.directAccount : t.directShare}</h3>
      <Badge tone={blocked ? 'warning' : 'neutral'}>{blocked ? t.restricted : t.noDirectRestriction}</Badge></div>
    <button className={'secondary' + (blocked ? '' : ' danger-text')} disabled={action.busy} onClick={() => void action.run(async () => {
      acceptRestrictions(await api.restrict(target, !blocked))
      if (blocked) return message(networkCopy, target.kind === 'share' ? 'shareAllowed' : 'accountAllowed')
      return message(networkCopy, target.kind === 'share' ? 'shareRestricted' : 'accountRestricted')
    })}>{action.busy ? t.saving : actionLabel}</button>
  </div><Notice feedback={action.feedback} /></div>
}

export function RestrictionsView(access: AccessProps) {
  const [target, setTarget] = useState<Target | null>(null)
  const t = useCopy(networkCopy)
  const lookup = useAction()
  const active = useRef<AbortController | null>(null)
  useEffect(() => () => active.current?.abort(), [])
  return <div className="view"><h1>{t.restrictions}</h1>
    <ValidatedForm className="panel padded stack" onSubmit={event => {
      event.preventDefault()
      const text = String(new FormData(event.currentTarget).get('id'))
      setTarget(null)
      void lookup.run(async () => {
        const id = requireIdentity(text, 'share')
        const controller = new AbortController()
        active.current = controller
        const next = await access.api.restrictionsSince(access.restrictions.version, controller.signal)
        if (controller.signal.aborted) return
        if (next) access.acceptRestrictions(next)
        setTarget({ kind: 'share', id })
      })
    }}><div className="field"><label htmlFor="target-id">{t.shareId}</label>
        <div className="account-search"><input id="target-id" name="id" required autoCapitalize="none" spellCheck={false}
          disabled={lookup.busy} onChange={() => { setTarget(null); lookup.clearFeedback() }} />
          <button disabled={lookup.busy}><Icon name={lookup.busy ? 'loader' : 'search'} size={16} />{t.checkRestriction}</button></div></div>
      <Notice feedback={lookup.feedback} />
    </ValidatedForm>
    {target && <section className="panel padded"><code>{encode(target.id)}</code>
      <DirectRestriction key={encode(target.id)} {...access} target={target} blocked={directlyRestricted(access.restrictions, target)} /></section>}
    <RestrictionList kind="account" {...access} />
    <RestrictionList kind="share" {...access} />
  </div>
}

function RestrictionList({ kind, api, restrictions, acceptRestrictions }: AccessProps & { kind: Target['kind'] }) {
  const t = useCopy(networkCopy)
  const action = useAction()
  const accounts = kind === 'account'
  const entries = accounts ? restrictions.accounts : restrictions.shares
  function remove(id: number[]) {
    void action.run(async () => {
      acceptRestrictions(await api.restrict({ kind, id }, false))
      return message(networkCopy, accounts ? 'accountAllowed' : 'shareAllowed')
    })
  }
  function copy(id: string) {
    void action.run(async () => {
      try { await navigator.clipboard.writeText(id) }
      catch { throw new MessageError(message(networkCopy, 'copyFailed')) }
      return message(networkCopy, 'shareIdCopied')
    })
  }
  return <section className="panel padded">
    <div className="section-title"><h2>{accounts ? t.restrictedAccounts : t.restrictedShares}</h2><Badge>{entries.length}</Badge></div>
    <Notice feedback={action.feedback} />
    {entries.length === 0 ? <p>{accounts ? t.noRestrictedAccounts : t.noRestrictedShares}</p> :
      <ul className="identity-list">{entries.map(bytes => {
        const id = encode(bytes)
        return <li key={id}>{accounts ? <a href={'#account/' + id}><code>{id}</code></a> : <code>{id}</code>}
          <div className="actions">{!accounts && <button type="button" className="quiet" title={t.copyShareId} aria-label={t.copyShareId + ' ' + id}
            disabled={action.busy} onClick={() => copy(id)}><Icon name="copy" size={16} /></button>}
            <button type="button" className="secondary" disabled={action.busy} aria-label={t.removeRestriction + ' ' + id}
              onClick={() => remove(bytes)}>{t.removeRestriction}</button></div></li>
      })}</ul>}
  </section>
}
