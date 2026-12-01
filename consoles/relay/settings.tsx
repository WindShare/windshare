import { Icon } from '../ui/Icon'
import { BackLink } from '../ui/layout'
import { sharedCopy } from '../ui/locales'
import { useCopy } from '../ui/use-locale'
import type { Capabilities, RelayClient } from './api'
import { relayCopy } from './locales'
import { ManagedTURN } from './managed-turn'

export function NodeSettings({ api, capabilities, onChangePassword }: {
  api: RelayClient
  capabilities: Capabilities
  onChangePassword: () => void
}) {
  const t = useCopy(relayCopy)
  const shared = useCopy(sharedCopy)
  return <div className="workspace">
    <div className="view settings-view">
      <BackLink href="#access">{t.backToAccess}</BackLink>
      <div className="page-title settings-title">
        <h1>{t.nodeSettings}</h1>
      </div>

      <section className="panel settings-list" aria-label={t.nodeSettings}>
        {capabilities.password_change && (
          <div className="settings-item">
            <div className="settings-row">
              <span className="settings-row-title">{t.ownerSignInTitle}</span>
              <button type="button" className="secondary" onClick={onChangePassword}>
                <Icon name="key" size={16} />{shared.changePassword}
              </button>
            </div>
          </div>
        )}

        {capabilities.managed_turn && <ManagedTURN api={api} />}

        {capabilities.contribution && (
          <a className="settings-item settings-link" href="#settings/contribution">
            <span className="settings-row-title">{t.contribution}</span>
            <span className="settings-chevron"><Icon name="right" size={18} /></span>
          </a>
        )}
      </section>
    </div>
  </div>
}
