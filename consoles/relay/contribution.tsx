import { useId, useLayoutEffect, useRef, useState } from 'react'
import { useAction, useResource } from '../ui/activity'
import { Icon } from '../ui/Icon'
import { BackLink, Notice, ReadError } from '../ui/layout'
import { message, MessageError } from '../ui/locale'
import { useCopy, useLocale } from '../ui/use-locale'
import { ValidatedForm } from '../ui/ValidatedForm'
import type { ContributionPolicy, ContributionSettings, RelayClient } from './api'
import {
  BYTES_PER_MEGABIT,
  GIB,
  MAX_CONNECTIONS,
  MAX_DAILY_GIB,
  MAX_RATE_MBPS,
  draftFromPolicy,
  formatLimit,
  hasLimitChanges,
  parseContributionDraft,
} from './contribution-policy'
import { relayCopy } from './locales'

function DisableContributionDialog({ onCancel, onConfirm }: {
  onCancel: () => void
  onConfirm: () => Promise<void>
}) {
  const t = useCopy(relayCopy)
  const action = useAction()
  const dialog = useRef<HTMLDialogElement>(null)
  const keepButton = useRef<HTMLButtonElement>(null)
  const backdropDown = useRef(false)
  const titleId = useId()

  useLayoutEffect(() => {
    const element = dialog.current!
    element.showModal()
    keepButton.current?.focus()
    return () => element.close()
  }, [])

  return <dialog ref={dialog} className="contribution-confirm" aria-labelledby={titleId}
    onCancel={event => {
      event.preventDefault()
      if (!action.busy) onCancel()
    }}
    onPointerDown={event => { backdropDown.current = event.target === event.currentTarget }}
    onClick={event => {
      const dismiss = backdropDown.current && event.target === event.currentTarget && !action.busy
      backdropDown.current = false
      if (dismiss) onCancel()
    }}>
    <div className="confirm-head">
      <span className="confirm-icon"><Icon name="alert" size={20} /></span>
      <h2 id={titleId}>{t.confirmDisableTitle}</h2>
    </div>
    <ul className="contribution-harms">
      <li>
        <strong>{t.disableHarmAccessTitle}</strong>
        <p>{t.disableHarmAccessBody}</p>
      </li>
      <li>
        <strong>{t.disableHarmActiveTitle}</strong>
        <p>{t.disableHarmActiveBody}</p>
      </li>
    </ul>
    <p className="contribution-alternative">{t.disablePriorityNote}</p>
    <Notice feedback={action.feedback} />
    <div className="dialog-actions">
      <button type="button" ref={keepButton} autoFocus className="secondary" disabled={action.busy} onClick={onCancel}>
        {t.keepEnabled}
      </button>
      <button type="button" className="destructive" disabled={action.busy}
        onClick={() => void action.run(onConfirm)}>
        {action.busy && <Icon name="loader" size={16} />}
        {action.busy ? t.disabling : t.confirmDisable}
      </button>
    </div>
  </dialog>
}

function ContributionEditor({ api, settings, onPolicySaved }: {
  api: RelayClient
  settings: ContributionSettings
  onPolicySaved: (policy: ContributionPolicy) => void
}) {
  const { locale } = useLocale()
  const t = relayCopy[locale]
  const toggleAction = useAction()
  const saveAction = useAction()
  const [draft, setDraft] = useState(() => draftFromPolicy(settings.policy))
  const [confirmingDisable, setConfirmingDisable] = useState(false)
  const policy = settings.policy
  const busy = toggleAction.busy || saveAction.busy
  const dirty = hasLimitChanges(policy, draft)

  const defaultDaily = t.defaultLimit(formatLimit(settings.defaults.daily_bytes, GIB, undefined, locale))
  const limits = [
    { key: 'daily_bytes', label: t.dailyBudget, unit: GIB, unitLabel: 'GiB', min: 0, max: MAX_DAILY_GIB, required: false, placeholder: defaultDaily },
    { key: 'bytes_per_second', label: t.publicRate, unit: BYTES_PER_MEGABIT, unitLabel: 'Mbps', min: 1 / BYTES_PER_MEGABIT, max: MAX_RATE_MBPS, required: false, placeholder: t.unlimited },
    { key: 'connections', label: t.publicConnections, unit: 1, unitLabel: undefined, min: 1, max: MAX_CONNECTIONS, required: true, placeholder: undefined },
  ] as const

  function handleToggle(nextEnabled: boolean) {
    if (!nextEnabled) {
      setConfirmingDisable(true)
      return
    }
    saveAction.clearFeedback()
    void toggleAction.run(async () => {
      const next: ContributionPolicy = { ...policy, enabled: true }
      await api.saveContribution(next)
      onPolicySaved(next)
      return message(relayCopy, 'contributionEnabled')
    })
  }

  async function confirmDisable() {
    // Persist against the server-accepted limits so unsaved or invalid form drafts cannot block turning off.
    const next: ContributionPolicy = { ...policy, enabled: false }
    await api.saveContribution(next)
    onPolicySaved(next)
    setDraft(draftFromPolicy(next))
    toggleAction.clearFeedback()
    saveAction.clearFeedback()
    setConfirmingDisable(false)
  }

  return <>
    <section className="panel padded contribution-panel">
      <div className="settings-row contribution-switch-row">
        <label className="contribution-switch-label" htmlFor="contribution-enabled">{t.contributionToggle}</label>
        <input id="contribution-enabled" type="checkbox" role="switch" checked={policy.enabled}
          disabled={busy} onChange={event => handleToggle(event.target.checked)} />
      </div>

      {!policy.enabled && (
        <div className="notice warning" role="status">
          <Icon name="alert" />
          <span>{t.disabledNotice}</span>
        </div>
      )}
      <Notice feedback={toggleAction.feedback} />

      <ValidatedForm className="contribution-form" onSubmit={event => {
        event.preventDefault()
        toggleAction.clearFeedback()
        void saveAction.run(async () => {
          const parsed = parseContributionDraft({ ...draft, enabled: policy.enabled })
          if (!parsed) throw new MessageError(message(relayCopy, 'invalidValues'))
          await api.saveContribution(parsed)
          onPolicySaved(parsed)
          setDraft(draftFromPolicy(parsed))
          return message(relayCopy, 'limitsSaved')
        })
      }}>
        <fieldset disabled={!policy.enabled || busy} className="contribution-limits">
          <legend>{t.contributionLimits}</legend>
          <div className="contribution-grid">
            {limits.map(({ key, label, unit, unitLabel, min, max, required, placeholder }) => {
              const ceiling = settings.ceiling[key]
              return <label className="field" key={key}>{label}
                <input type="number" required={required} min={min} max={max} step={unit === 1 ? 1 : 'any'}
                  placeholder={placeholder} value={draft[key]}
                  onChange={event => setDraft(current => ({ ...current, [key]: event.target.value }))} />
                {ceiling != null && (
                  <small>{t.ceiling} {formatLimit(ceiling, unit, unitLabel, locale)}</small>
                )}
              </label>
            })}
            <label className="field">{t.hostUplink}
              <input type="number" min={1 / BYTES_PER_MEGABIT} max={MAX_RATE_MBPS} step="any" value={draft.host_uplink}
                onChange={event => setDraft(current => ({ ...current, host_uplink: event.target.value }))} />
            </label>
          </div>
          <div className="actions contribution-actions">
            <button type="submit" disabled={!dirty || !policy.enabled || busy}>
              {saveAction.busy ? t.saving : t.saveChanges}
            </button>
            {dirty && policy.enabled && (
              <button type="button" className="quiet" disabled={busy}
                onClick={() => {
                  setDraft(draftFromPolicy(policy))
                  saveAction.clearFeedback()
                }}>
                {t.discardChanges}
              </button>
            )}
          </div>
        </fieldset>
        <Notice feedback={saveAction.feedback} />
      </ValidatedForm>
    </section>

    {confirmingDisable && (
      <DisableContributionDialog
        onCancel={() => setConfirmingDisable(false)}
        onConfirm={confirmDisable}
      />
    )}
  </>
}

export function ContributionPage({ api }: { api: RelayClient }) {
  const t = useCopy(relayCopy)
  const resource = useResource(api.contribution)
  return <div className="workspace">
    <div className="view settings-view">
      <BackLink href="#settings">{t.backToSettings}</BackLink>
      <div className="page-title settings-title">
        <div>
          <h1>{t.contribution}</h1>
          <p className="page-subtitle">{t.contributionSubtitle}</p>
        </div>
      </div>
      <ReadError error={resource.error} retry={resource.retry} />
      {!resource.value && resource.busy && (
        <section className="panel">
          <p className="pending" role="status"><Icon name="loader" />{t.loadingContribution}</p>
        </section>
      )}
      {resource.value && (
        <ContributionEditor
          api={api}
          settings={resource.value}
          onPolicySaved={policy => resource.update(current => ({ ...current, policy }))}
        />
      )}
    </div>
  </div>
}
