import { useEffect, type KeyboardEvent } from 'react'
import type { ReceiveCommands } from '../../capability/receive-entry'
import { PortalIcon } from '../PortalIcon'
import { usePortalCopy } from '../locales/use-portal-copy'
import { ReceiveForm } from './ReceiveForm'
import { ClientDownloads } from './ClientDownloads'
import { ShareGuide } from './ShareGuide'
import { loadOfficialDownloads, prefetchOfficialDownloads } from './official-downloads'
import { detectVisitorEnvironment } from './download-visitor'
import { buildQuickInstallCommand } from './release-downloads'
import { CONSOLE_TABS, type PortalTab } from './tabs'

function tabNeedsReleaseManifest(tab: PortalTab, hasUnixQuickInstall: boolean): boolean {
  return tab === 'download' || (tab === 'cli' && !hasUnixQuickInstall)
}

export function ShareConsole({ controller, activeTab, onTabChange }: {
  readonly controller: ReceiveCommands
  readonly activeTab: PortalTab
  readonly onTabChange: (tab: PortalTab) => void
}) {
  const t = usePortalCopy()
  const hasUnixQuickInstall = buildQuickInstallCommand(detectVisitorEnvironment()) !== undefined

  // Defer fetching /downloads/manifest.json until the visitor actually intends to
  // inspect downloads (or CLI downloads on Windows) so homepage receive traffic
  // makes zero extra requests and consumes zero Cloudflare Worker invocations.
  // Explicit tab activation uses loadOfficialDownloads so a prior transient
  // hover/focus failure can recover instead of permanently locking fallback mode.
  useEffect(() => {
    if (tabNeedsReleaseManifest(activeTab, hasUnixQuickInstall)) {
      loadOfficialDownloads()
    }
  }, [activeTab, hasUnixQuickInstall])

  const navigateTabs = (event: KeyboardEvent<HTMLDivElement>) => {
    const index = CONSOLE_TABS.findIndex(tab => tab.id === activeTab)
    const last = CONSOLE_TABS.length - 1
    const next = { ArrowRight: (index + 1) % CONSOLE_TABS.length,
      ArrowLeft: (index + last) % CONSOLE_TABS.length, Home: 0, End: last }[event.key]
    if (next === undefined) return
    const tab = CONSOLE_TABS[next]
    if (!tab) return
    event.preventDefault()
    onTabChange(tab.id)
    event.currentTarget.querySelector<HTMLButtonElement>(`#portal-tab-${tab.id}`)?.focus()
  }

  return (
    <div className="portal-console-card" id="cli">
      <div className="portal-console-tabs" role="tablist" aria-label={t.consoleLabel} onKeyDown={navigateTabs}>
        {CONSOLE_TABS.map(tab => {
          const prefetch = tabNeedsReleaseManifest(tab.id, hasUnixQuickInstall)
            ? prefetchOfficialDownloads
            : undefined
          return <button key={tab.id} type="button" role="tab"
            id={`portal-tab-${tab.id}`} aria-controls={`portal-panel-${tab.id}`}
            aria-selected={activeTab === tab.id} tabIndex={activeTab === tab.id ? 0 : -1}
            className="portal-tab-btn" onClick={() => onTabChange(tab.id)}
            onPointerEnter={prefetch} onFocus={prefetch}>
            <PortalIcon name={tab.icon} size={17} /><span>{t[tab.label]}</span>
          </button>
        })}
      </div>
      {/* Keep form and disclosure state mounted without sizing the active tab from hidden content. */}
      {CONSOLE_TABS.map(tab => <div key={tab.id} role="tabpanel" className="portal-tab-panel"
        id={`portal-panel-${tab.id}`} aria-labelledby={`portal-tab-${tab.id}`} hidden={activeTab !== tab.id}>
        {tab.id === 'receive' && <ReceiveForm controller={controller} active={activeTab === 'receive'} />}
        {tab.id === 'cli' && <ShareGuide />}
        {tab.id === 'download' && <ClientDownloads active={activeTab === 'download'} />}
      </div>)}
    </div>
  )
}
