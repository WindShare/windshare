import { useId, useLayoutEffect, useRef, useState } from 'react'
import { useAction, useResource } from '../ui/activity'
import { Icon } from '../ui/Icon'
import { BackLink, Notice, ReadError } from '../ui/layout'
import { message, MessageError } from '../ui/locale'
import { useCopy, useLocale } from '../ui/use-locale'
import { ValidatedForm } from '../ui/ValidatedForm'
import type { ContributionSettings, RelayClient } from './api'
import {
  BYTES_PER_MEGABIT,
  GIB,
  MAX_CONNECTIONS,
  MAX_DAILY_GIB,
  MAX_RATE_MBPS,
  MIN_CONNECTIONS,
  draftFromPolicy,
  formatLimit,
  parseContributionChanges,
  publicConnectionSplit,
  type ContributionLimitEdits,
  type ContributionLimitKey,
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
  onPolicySaved: (settings: ContributionSettings) => void
}) {
  const { locale } = useLocale()
  const t = relayCopy[locale]
  const toggleAction = useAction()
  const saveAction = useAction()
  const [edits, setEdits] = useState<ContributionLimitEdits>({})
  const [confirmingDisable, setConfirmingDisable] = useState(false)
  const policy = settings.policy
  const saved = draftFromPolicy(policy)
  const draft = { ...saved, ...edits }
  const busy = toggleAction.busy || saveAction.busy
  const dirty = Object.keys(edits).length > 0

  function editLimit(key: ContributionLimitKey, value: string) {
    setEdits(previous => {
      const next = { ...previous }
      if (value.trim() === saved[key]) delete next[key]
      else next[key] = value
      return next
    })
  }

  const defaultDaily = t.defaultLimit(formatLimit(settings.defaults.daily_bytes, GIB, undefined, locale))
  const automatic = t.automaticConnections(settings.defaults.connections.toLocaleString(locale))
  const limits = [
    { key: 'daily_bytes', label: t.dailyBudget, unit: GIB, unitLabel: 'GiB', min: 0, max: MAX_DAILY_GIB, placeholder: defaultDaily },
    { key: 'bytes_per_second', label: t.publicRate, unit: BYTES_PER_MEGABIT, unitLabel: 'Mbps', min: 1 / BYTES_PER_MEGABIT, max: MAX_RATE_MBPS, placeholder: t.unlimited },
    { key: 'connections', label: t.publicConnections, unit: 1, unitLabel: undefined, min: MIN_CONNECTIONS, max: MAX_CONNECTIONS, placeholder: automatic },
  ] as const

  function handleToggle(nextEnabled: boolean) {
    if (!nextEnabled) {
      setConfirmingDisable(true)
      return
    }
    saveAction.clearFeedback()
    void toggleAction.run(async () => {
      onPolicySaved(await api.updateContribution({ enabled: true }))
      setEdits({})
      return message(relayCopy, 'contributionEnabled')
    })
  }

  async function confirmDisable() {
    onPolicySaved(await api.updateContribution({ enabled: false }))
    setEdits({})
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
        if (!dirty) return
        toggleAction.clearFeedback()
        void saveAction.run(async () => {
          const changes = parseContributionChanges(edits)
          if (!changes) throw new MessageError(message(relayCopy, 'invalidValues'))
          onPolicySaved(await api.updateContribution(changes))
          setEdits({})
          return message(relayCopy, 'limitsSaved')
        })
      }}>
        <fieldset disabled={!policy.enabled || busy} className="contribution-limits">
          <legend>{t.contributionLimits}</legend>
          <div className="limits-grid">
            {limits.map(({ key, label, unit, unitLabel, min, max, placeholder }) => {
              const ceiling = settings.ceiling[key]
              const split = key === 'connections' && policy.enabled
                ? publicConnectionSplit(draft.connections, settings)
                : null
              return <label className="field" key={key}>{label}
                <input type="number" min={min} max={max} step={unit === 1 ? 1 : 'any'}
                  placeholder={placeholder} value={draft[key]}
                  onChange={event => editLimit(key, event.target.value)} />
                {key === 'connections' && draft.connections && policy.enabled && (
                  <small>{t.clearForAutomatic(automatic)}</small>
                )}
                {split && (
                  <small>{t.publicConnectionSplit(split.maxSenders, split.reservedReceivers)}</small>
                )}
                {ceiling != null && (
                  <small>{t.ceiling} {formatLimit(ceiling, unit, unitLabel, locale)}</small>
                )}
              </label>
            })}
            <label className="field">{t.hostUplink}
              <input type="number" min={1 / BYTES_PER_MEGABIT} max={MAX_RATE_MBPS} step="any" value={draft.host_uplink}
                onChange={event => editLimit('host_uplink', event.target.value)} />
            </label>
          </div>
          <div className="actions contribution-actions">
            <button type="submit" disabled={!dirty || !policy.enabled || busy}>
              {saveAction.busy ? t.saving : t.saveChanges}
            </button>
            {dirty && policy.enabled && (
              <button type="button" className="quiet" disabled={busy}
                onClick={() => {
                  setEdits({})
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
          onPolicySaved={settings => resource.update(() => settings)}
        />
      )}
    </div>
  </div>
}
