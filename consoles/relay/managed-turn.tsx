import { useState } from 'react'
import { message } from '../ui/locale'
import { ValidatedForm } from '../ui/ValidatedForm'
import { useAction, useResource } from '../ui/activity'
import { Notice, ReadError } from '../ui/layout'
import { useCopy } from '../ui/use-locale'
import { relayCopy } from './locales'
import type { RelayClient, TURNLimits } from './api'

const MAX_ATTEMPTS = 2 ** 32 - 1

const CLOUDFLARE_BILLING_DASHBOARD_URL = 'https://dash.cloudflare.com/?to=/:account/billing'

export function ManagedTURN({ api }: { api: RelayClient }) {
  const t = useCopy(relayCopy)
  const status = useResource(api.turnStatus)
  const action = useAction()
  const [edits, setEdits] = useState<Partial<Record<keyof TURNLimits, string>>>({})
  const settings = status.value
  const dirty = Object.keys(edits).length > 0
  return (
    <div className="settings-item managed-turn">
      <div className="settings-row">
        <div className="settings-row-copy">
          <label htmlFor="managed-turn-switch" className="settings-row-title">
            {t.managedTURN}
          </label>
          <p id="turn-quota">
            {t.managedTURNHint}{' '}
            <a
              href={CLOUDFLARE_BILLING_DASHBOARD_URL}
              target="_blank"
              rel="noopener noreferrer"
            >
              {t.managedTURNBilling}
            </a>
          </p>
        </div>
        <input
          id="managed-turn-switch"
          type="checkbox"
          role="switch"
          aria-describedby="turn-quota"
          checked={status.value?.enabled ?? false}
          disabled={action.busy || status.busy || status.value === undefined}
          onChange={(event) => {
            const enabled = event.currentTarget.checked
            void action.run(async () => {
              const value = await api.toggleTURN(enabled)
              status.update(() => value)
            })
          }}
        />
      </div>
      {settings && (
        <ValidatedForm className="turn-limits" onSubmit={event => {
          event.preventDefault()
          if (!dirty) return
          const draft = { ...settings.limits, ...edits }
          void action.run(async () => {
            const value = await api.updateTURNLimits({ hourly: Number(draft.hourly), daily: Number(draft.daily) })
            status.update(() => value)
            setEdits({})
            return message(relayCopy, 'limitsSaved')
          })
        }}>
          <fieldset disabled={action.busy || status.busy}>
            <legend>{t.turnLimits}</legend>
            <div className="limits-grid">
              {(['hourly', 'daily'] as const).map(period => (
                <label key={period} className="field">
                  <span>{period === 'hourly' ? t.turnHourly : t.turnDaily}</span>
                  <input type="number" required min={1} max={MAX_ATTEMPTS} step={1}
                    value={edits[period] ?? settings.limits[period]}
                    onChange={event => {
                      const value = event.target.value
                      action.clearFeedback()
                      setEdits(previous => ({ ...previous, [period]: value }))
                    }} />
                  <small>{t.turnUsed(settings.used[period])}</small>
                </label>
              ))}
            </div>
            <p>{t.turnLimitHint}</p>
            {dirty && (
              <div className="actions">
                <button type="submit">{action.busy ? t.saving : t.saveChanges}</button>
                <button type="button" className="quiet" onClick={() => {
                  setEdits({})
                  action.clearFeedback()
                }}>{t.discardChanges}</button>
              </div>
            )}
          </fieldset>
        </ValidatedForm>
      )}
      <ReadError error={status.error} retry={status.retry} />
      <Notice feedback={action.feedback} />
    </div>
  )
}
