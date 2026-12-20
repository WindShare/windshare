import { useEffect, useState } from 'react'
import { Icon } from '../ui/Icon'
import { sharedCopy } from '../ui/locales'
import { message } from '../ui/locale'
import { ValidatedForm } from '../ui/ValidatedForm'
import { useAction, useResource } from '../ui/activity'
import { Notice, ReadError } from '../ui/layout'
import { useCopy } from '../ui/use-locale'
import { relayCopy } from './locales'
import type { RelayClient, TURNLimits } from './api'

const MAX_ATTEMPTS = 2 ** 32 - 1
const HOUR_MS = 60 * 60 * 1000
const periods = ['hourly', 'daily'] as const
type Draft = Partial<Record<keyof TURNLimits, string>>

function changedLimits(saved: TURNLimits | undefined, edits: Draft): Partial<TURNLimits> {
  const changes: Partial<TURNLimits> = {}
  for (const period of periods) {
    const value = edits[period]
    if (value !== undefined && Number(value) !== saved?.[period]) changes[period] = Number(value)
  }
  return changes
}

function useUsageRefresh(reload: () => Promise<void>, enabled: boolean) {
  useEffect(() => {
    if (!enabled) return
    // A suspended tab can miss both the UTC hour and day boundaries.
    const refresh = () => {
      if (document.visibilityState === 'visible') void reload()
    }
    const timer = window.setTimeout(refresh, HOUR_MS - Date.now() % HOUR_MS)
    document.addEventListener('visibilitychange', refresh)
    return () => {
      window.clearTimeout(timer)
      document.removeEventListener('visibilitychange', refresh)
    }
  }, [enabled, reload])
}

const CLOUDFLARE_BILLING_DASHBOARD_URL = 'https://dash.cloudflare.com/?to=/:account/billing'

export function ManagedTURN({ api }: { api: RelayClient }) {
  const t = useCopy(relayCopy)
  const shared = useCopy(sharedCopy)
  const status = useResource(api.turnStatus)
  const action = useAction()
  const [edits, setEdits] = useState<Draft>({})
  const settings = status.value
  const changes = changedLimits(settings?.limits, edits)
  const dirty = Object.keys(changes).length > 0
  useUsageRefresh(status.reload, !!settings && !status.busy && !action.busy)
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
          void action.run(async () => {
            const value = await api.updateTURNLimits(changes)
            status.update(() => value)
            setEdits({})
            return message(relayCopy, 'limitsSaved')
          })
        }}>
          <fieldset disabled={action.busy || status.busy}>
            <legend>
              <span>{t.turnLimits}</span>
              <button type="button" className="quiet icon-button" disabled={action.busy || status.busy}
                aria-label={shared.refresh} title={shared.refresh} onClick={status.reload}>
                <Icon name={status.busy ? 'loader' : 'refresh'} size={17} />
              </button>
            </legend>
            <div className="limits-grid">
              {periods.map(period => (
                <label key={period} className="field">
                  <span>{period === 'hourly' ? t.turnHourly : t.turnDaily}</span>
                  <input type="number" required min={1} max={MAX_ATTEMPTS} step={1}
                    value={edits[period] ?? settings.limits[period]}
                    onChange={event => {
                      const value = event.target.value
                      action.clearFeedback()
                      setEdits(previous => {
                        const next = { ...previous }
                        if (value === String(settings.limits[period])) delete next[period]
                        else next[period] = value
                        return next
                      })
                    }} />
                  <small>{t.turnUsed(settings.used[period])}</small>
                </label>
              ))}
            </div>
            <p>{t.turnLimitHint(settings.device_per_minute)}</p>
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
