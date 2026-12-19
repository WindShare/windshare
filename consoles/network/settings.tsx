import { useState } from 'react'
import { useAction } from '../ui/activity'
import type { NumberField, usePolicyEditor } from './policy-editor'
import { ValidatedForm } from '../ui/ValidatedForm'
import { RequestError } from '../ui/request'
import { message, MessageError } from '../ui/locale'
import { useCopy, useLocale } from '../ui/use-locale'
import { networkCopy } from './locales'
import { DateStamp, Notice } from '../ui/layout'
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

function MailNotice({ mail, registration_mode }: PolicySnapshot) {
  const paused = registration_mode === 'email'
  if (mail.state === 'disabled' && (paused || mail.reason !== 'missing_sender')) {
    return <Notice feedback={{ kind: 'error', message: { format: locale => {
      const copy = networkCopy[locale]
      return copy.mailDisabled[mail.reason] + (paused ? copy.mailPaused : '')
    } } }} />
  }
  const delivery = mail.state === 'configured' ? mail.delivery : null
  if (delivery?.state === 'blocked') {
    return <Notice feedback={{ kind: 'error', message: { format: locale => {
      const copy = networkCopy[locale]
      return copy.repairMail(copy.mailFailures[delivery.reason]) + (paused ? copy.mailPaused : '')
    } } }} />
  }
  if (paused && delivery?.state === 'needs_test') {
    return <Notice feedback={{ kind: 'error', message: message(networkCopy, 'mailBlocked') }} />
  }
  return null
}

function PublicMailCheck({ api, saved, mail, failure, action, saving, refresh }: {
  refresh: () => Promise<void>
  api: AuthorityClient
  saved: (policy: PolicySnapshot) => void
  mail: Exclude<PolicySnapshot['mail'], { state: 'disabled' }>
  failure: PolicySnapshot['last_mail_failure']
  action: ReturnType<typeof useAction>
  saving: boolean
}) {
  const t = useCopy(networkCopy)
  const [email, setEmail] = useState('')
  const [delivery, setDelivery] = useState<Awaited<ReturnType<AuthorityClient['testPublicMail']>>>()
  const [code, setCode] = useState('')
  const block = mail.delivery.state === 'blocked' ? mail.delivery : null
  const showFailure = failure && (failure.reason !== block?.reason || failure.at !== block.at)

  async function test() {
    try {
      if (!delivery) {
        setDelivery(await api.testPublicMail(email.trim()))
        return
      }
      saved(await api.confirmPublicMail(delivery.address, delivery.challenge.id, code.trim()))
      setDelivery(undefined)
      setCode('')
      return message(networkCopy, 'mailVerified')
    } catch (error) {
      if (error instanceof RequestError && error.code === 'email_code_rejected') {
        setDelivery(undefined)
        setCode('')
      }
      // A failed send can change the registration gate without a write receipt.
      if (!(error instanceof RequestError) || error.status >= 500 || error.code === 'email_code_rejected') void refresh()
      throw error
    }
  }

  return <div className="panel padded mail-test">
    <details>
      <summary>{mail.verified_at !== null ? t.retestMail : t.testMail}<span className="muted">{mail.sender}</span></summary>
      <ValidatedForm className="stack" onSubmit={event => {
        event.preventDefault()
        void action.run(test)
      }}>
        <fieldset className="stack" disabled={action.busy || saving}>
          {delivery ? <div className="field">
            <label htmlFor="test-code">{t.testMailCode(delivery.address)}</label>
            <input id="test-code" required autoComplete="one-time-code" inputMode="numeric" pattern="[0-9]{6}"
              title={t.wrongMailCode} value={code} onChange={event => setCode(event.target.value)} />
          </div> : <div className="field">
            <label htmlFor="test-inbox">{t.testMailbox}</label>
            <input id="test-inbox" type="email" required value={email} onChange={event => setEmail(event.target.value)} />
            <p className="muted">{t.testMailHint}</p>
          </div>}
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
    {mail.verified_at !== null && <p className="muted">{t.lastMailCheck} · <DateStamp millis={mail.verified_at * 1000} seconds /></p>}
    {showFailure && <p className="muted">{t.lastMailFailure} · {t.mailFailures[failure.reason]} · <DateStamp millis={failure.at * 1000} seconds /></p>}
  </div>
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
  const mailAction = useAction()
  const publicMail = snapshot.mail.state === 'configured' && snapshot.mail.delivery.state === 'ready'
  const countNeedsMail = snapshot.account_count >= snapshot.email_threshold
  const blockedChange = !publicMail && (changes.registration === 'email' ||
    (changes.registration === 'by_account_count' && countNeedsMail))
  const unavailableLabel = snapshot.mail.state === 'disabled' ? t.mailRequired : t.mailCheckRequired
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
    <MailNotice {...snapshot} />
    {snapshot.mail.state !== 'disabled' &&
      <PublicMailCheck key={snapshot.mail.sender} api={api} saved={saved} mail={snapshot.mail}
        failure={snapshot.last_mail_failure} action={mailAction} saving={action.busy} refresh={refresh} />}
    <ValidatedForm className="panel padded" onSubmit={event => {
      event.preventDefault()
      void action.run(async () => {
        const { daily_bytes } = changes
        if (daily_bytes !== undefined && (!Number.isSafeInteger(daily_bytes) || daily_bytes <= 0)) {
          throw new MessageError(message(networkCopy, 'invalidAllowance'))
        }
        try {
          saved(await api.updateSettings(changes))
        } catch (error) {
          if (error instanceof RequestError && error.code === 'public_mail_required') void refresh()
          throw error
        }
        discard()
        return message(networkCopy, 'settingsSaved')
      })
    }}><fieldset disabled={action.busy || mailAction.busy} className="policy-fields" aria-label={t.networkPolicy}>
        <fieldset className="stack"><legend>{t.registration}</legend>
          <div className="field"><label htmlFor="registration">{t.registrationMethod}</label>
            <select id="registration" value={value.mode}
              onChange={event => edit('mode', event.target.value as Settings['registration'])}>
              <option value="by_account_count" disabled={countNeedsMail && !publicMail}>{t.byAccountCount}</option>
              <option value="automatic">{t.automatic}</option><option value="proof_of_work">{t.proofOfWork}</option>
              <option value="email" disabled={!publicMail}>{publicMail ? t.verifyEmail : unavailableLabel}</option>
            </select></div>
          <p className="muted">{t.defaultRegistrationMode(modes[snapshot.registration_mode])}</p>
          {!publicMail && value.mode === 'by_account_count' && !countNeedsMail &&
            <p className="muted">{t.testMailPolicy(snapshot.email_threshold.toLocaleString(locale))}</p>}
          {showDifficulty && field('bits', t.difficulty, 16, 30)}
          {field('gib', t.allowance, 1 / GIB)}
          {field('priorityMinutes', t.priorityMinutes, 1, 1440)}
        </fieldset>
        <fieldset className="rate-grid"><legend>{t.rateLimits}</legend>
          {field('sourceBurst', t.sourceBurst, 1)}{field('sourceRefill', t.sourceRefill, 1)}
          {field('globalBurst', t.networkBurst, 1)}{field('globalRefill', t.networkRefill, 1)}
        </fieldset>
        <div className="actions"><button disabled={!hasEdits || blockedChange}>
          {action.busy ? t.saving : t.savePolicy}</button>
          {hasEdits && <button className="quiet" type="button" onClick={discard}>{t.discard}</button>}</div>
      </fieldset><Notice feedback={action.feedback} />
    </ValidatedForm></div>
}
