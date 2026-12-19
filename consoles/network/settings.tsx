import { useState } from 'react'
import { useAction } from '../ui/activity'
import type { NumberField, usePolicyEditor } from './policy-editor'
import { ValidatedForm } from '../ui/ValidatedForm'
import { message, MessageError } from '../ui/locale'
import { useCopy, useLocale } from '../ui/use-locale'
import { networkCopy } from './locales'
import { Notice } from '../ui/layout'
import { Icon } from '../ui/Icon'
import type { AuthorityClient } from './api'
import { GIB, type MilestoneReview, type PolicySnapshot, type Settings, type Snapshot } from './model'

function MilestoneReviews({ reviews, api, saved }: {
  reviews: MilestoneReview[]
  api: AuthorityClient
  saved: (reviews: MilestoneReview[]) => void
}) {
  const t = useCopy(networkCopy)
  const action = useAction()
  if (reviews.length === 0) return null
  return <div className="milestone-list">
    {reviews.map(review => <div key={review.count} className="milestone" role="status">
      <div className="milestone-body"><Icon name="alert" size={17} /><span>{t.milestone(review.count)}</span></div>
      <button type="button" className="quiet" disabled={action.busy} onClick={() => void action.run(async () => {
        saved(await api.dismissReview(review.count))
      })}>{t.dismissMilestone}</button>
    </div>)}
    <Notice feedback={action.feedback} />
  </div>
}

function PublicMailCheck({ api, refresh, byCount }: {
  api: AuthorityClient
  refresh: () => Promise<void>
  byCount: boolean
}) {
  const t = useCopy(networkCopy)
  const action = useAction()
  const [email, setEmail] = useState('')
  const [delivery, setDelivery] = useState<Awaited<ReturnType<AuthorityClient['testPublicMail']>>>()
  const [code, setCode] = useState('')

  return <details className="panel padded mail-test">
    <summary>{t.testMail}</summary>
    <ValidatedForm className="stack" onSubmit={event => {
      event.preventDefault()
      void action.run(async () => {
        if (!delivery) {
          setDelivery(await api.testPublicMail(email.trim()))
          return
        }
        await api.confirmPublicMail(delivery.address, delivery.challenge.id, code.trim())
        await refresh()
      })
    }}>
      <fieldset className="stack" disabled={action.busy}>
        {delivery ? <div className="field">
          <label htmlFor="test-code">{t.testMailCode(delivery.address)}</label>
          <input id="test-code" required autoComplete="one-time-code" inputMode="numeric" pattern="[0-9]{6}"
            title={t.wrongMailCode} value={code} onChange={event => setCode(event.target.value)} />
        </div> : <div className="field">
          <label htmlFor="test-inbox">{t.testMailbox}</label>
          <input id="test-inbox" type="email" required value={email} onChange={event => setEmail(event.target.value)} />
          <p className="muted">{t.testMailHint}</p>
        </div>}
        {byCount && <p className="muted">{t.testMailPolicy}</p>}
        <div className="actions">
          {delivery ? <button>{action.busy ? t.verifyingTest : t.confirmTest}</button>
            : <button>{action.busy ? t.sendingTest : t.sendTest}</button>}
          {delivery && <button type="button" className="quiet" onClick={() => {
            setDelivery(undefined)
            setCode('')
            action.clearFeedback()
          }}>{t.changeTestInbox}</button>}
        </div>
      </fieldset>
      <Notice feedback={action.feedback} />
    </ValidatedForm>
  </details>
}

export function PolicySettings({ snapshot, api, saved, reviewsSaved, editor, refresh }: {
  refresh: () => Promise<void>
  editor: ReturnType<typeof usePolicyEditor>
  snapshot: Snapshot
  api: AuthorityClient
  saved: (policy: PolicySnapshot) => void
  reviewsSaved: (reviews: MilestoneReview[]) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const { value, changes, showDifficulty, edit, discard, action } = editor
  const hasEdits = Object.keys(changes).length > 0
  const publicMail = snapshot.mail_capability === 'public'
  const mailLabels = { public: t.verifyEmail, profile_only: t.mailCheckRequired, disabled: t.mailRequired }
  const modes = { automatic: t.automatic, proof_of_work: t.proofOfWork, email: t.verifyEmail }
  function field(key: NumberField, label: string, min: number, max?: number) {
    return <div className="field"><label htmlFor={key}>{label}</label><input id={key} type="number" required min={min}
      step={key === 'gib' || key === 'priorityMinutes' ? 'any' : 1} max={max ?? (key === 'gib' ? Number.MAX_SAFE_INTEGER / GIB : Number.MAX_SAFE_INTEGER)} value={value[key]}
      onChange={event => edit(key, event.target.value)} /></div>
  }
  return <div className="view"><div className="page-title"><h1>{t.networkPolicy}</h1>
    <dl className="account-count"><dt><Icon name="user" size={17} />{t.registeredAccounts}</dt>
      <dd>{snapshot.account_count.toLocaleString(locale)}</dd></dl></div>
    <MilestoneReviews reviews={snapshot.reviews} api={api} saved={reviewsSaved} />
    {!publicMail && snapshot.settings.registration === 'email' &&
      <Notice feedback={{ kind: 'error', message: message(networkCopy, 'mailBlocked') }} />}
    {snapshot.mail_capability === 'profile_only' &&
      <PublicMailCheck api={api} refresh={refresh} byCount={snapshot.settings.registration === 'by_account_count'} />}
    <ValidatedForm className="panel padded" onSubmit={event => {
      event.preventDefault()
      void action.run(async () => {
        const { daily_bytes } = changes
        if (daily_bytes !== undefined && (!Number.isSafeInteger(daily_bytes) || daily_bytes <= 0)) {
          throw new MessageError(message(networkCopy, 'invalidAllowance'))
        }
        saved(await api.updateSettings(changes))
        discard()
        return message(networkCopy, 'settingsSaved')
      })
    }}><fieldset disabled={action.busy} className="policy-fields" aria-label={t.networkPolicy}>
        <fieldset className="stack"><legend>{t.registration}</legend>
          <div className="field"><label htmlFor="registration">{t.registrationMethod}</label>
            <select id="registration" value={value.mode}
              onChange={event => edit('mode', event.target.value as Settings['registration'])}>
              <option value="by_account_count">{t.byAccountCount}</option>
              <option value="automatic">{t.automatic}</option><option value="proof_of_work">{t.proofOfWork}</option>
              <option value="email" disabled={!publicMail}>{mailLabels[snapshot.mail_capability]}</option>
            </select></div>
          <p className="muted">{t.defaultRegistrationMode(modes[snapshot.registration_mode])}</p>
          {publicMail && <div className="actions"><span className="badge good">{t.mailVerified}</span></div>}
          {showDifficulty && field('bits', t.difficulty, 16, 30)}
          {field('gib', t.allowance, 1 / GIB)}
          {field('priorityMinutes', t.priorityMinutes, 1, 1440)}
        </fieldset>
        <fieldset className="rate-grid"><legend>{t.rateLimits}</legend>
          {field('sourceBurst', t.sourceBurst, 1)}{field('sourceRefill', t.sourceRefill, 1)}
          {field('globalBurst', t.networkBurst, 1)}{field('globalRefill', t.networkRefill, 1)}
        </fieldset>
        <div className="actions"><button disabled={!hasEdits || (changes.registration === 'email' && !publicMail)}>
          {action.busy ? t.saving : t.savePolicy}</button>
          {hasEdits && <button className="quiet" type="button" onClick={discard}>{t.discard}</button>}</div>
      </fieldset><Notice feedback={action.feedback} />
    </ValidatedForm></div>
}
