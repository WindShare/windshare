import { useEffect, useState } from 'react'
import { PortalIcon } from '../PortalIcon'
import { PORTAL_LINKS } from '../navigation'
import { usePortalCopy } from '../locales/use-portal-copy'
import {
  buildQuickInstallCommand,
  detectVisitorEnvironment,
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  getReleaseDownloads,
  groupReleaseAssets,
  hasMultipleArchesForTarget,
  selectRecommendedAsset,
  type ReleaseDownloadsManifest,
} from './release-downloads'

const COPY_FEEDBACK_MS = 2400

const CLIENT_PLATFORM_GROUPS = [
  { label: 'desktopDevices', icon: 'monitor', platforms: ['Windows', 'macOS', 'Linux'] },
  { label: 'mobileDevices', icon: 'smartphone', platforms: ['Android', 'iOS'] },
] as const

export function ClientDownloads() {
  const t = usePortalCopy()
  const releaseDownloads = getReleaseDownloads()
  const visitor = detectVisitorEnvironment()
  const recommended = releaseDownloads === undefined
    ? undefined
    : selectRecommendedAsset(releaseDownloads, visitor, {
        preferredKind: 'desktop',
        allowOtherKind: true,
      })
  // Prefer the curl installer on macOS/Linux CLI-only releases to avoid browser
  // Gatekeeper quarantine while keeping direct archives one click below.
  const quickInstallCommand = releaseDownloads !== undefined && recommended?.kind === 'cli'
    ? buildQuickInstallCommand(visitor)
    : undefined

  return (
    <div className="portal-client-downloads">
      <div className="portal-panel-heading">
        <h2>{t.clientsTitle}</h2>
        <p>{t.clientsDescription}</p>
      </div>
      {quickInstallCommand !== undefined && (
        <QuickInstallBar command={quickInstallCommand} />
      )}
      {quickInstallCommand === undefined && recommended !== undefined && releaseDownloads !== undefined && (
        <a className="portal-btn-primary portal-client-download" href={recommended.href} download={recommended.filename}>
          <PortalIcon name="download" size={18} />
          <span>{formatDownloadAction(t, recommended, { includeArch: hasMultipleArchesForTarget(releaseDownloads, recommended) })}</span>
        </a>
      )}
      {releaseDownloads === undefined
        ? <PlatformOverview />
        : <ReleaseAssetList manifest={releaseDownloads} />}
      {recommended === undefined && (
        <a className="portal-btn-primary portal-client-download" href={PORTAL_LINKS.releases}
          target="_blank" rel="noopener noreferrer">
          <PortalIcon name="download" size={18} />
          <span>{releaseDownloads === undefined ? t.downloadClient : t.allReleases}</span>
        </a>
      )}
      <div className="portal-client-resources">
        {recommended !== undefined && (
          <a className="portal-text-link" href={PORTAL_LINKS.releases} target="_blank" rel="noopener noreferrer">
            <span>{t.allReleases}</span><PortalIcon name="arrow" size={14} />
          </a>
        )}
        <a className="portal-text-link" href={PORTAL_LINKS.installation} target="_blank" rel="noopener noreferrer">
          <span>{t.installGuide}</span><PortalIcon name="arrow" size={14} />
        </a>
        <a className="portal-text-link" href={PORTAL_LINKS.repository} target="_blank" rel="noopener noreferrer">
          <PortalIcon name="github" size={15} /><span>{t.viewSource}</span>
        </a>
      </div>
      <div className="portal-privacy-note"><PortalIcon name="globe" size={15} /><span>{t.recipientNoInstall}</span></div>
    </div>
  )
}

function QuickInstallBar({ command }: { readonly command: string }) {
  const t = usePortalCopy()
  const [status, setStatus] = useState<'idle' | 'copying' | 'copied' | 'failed'>('idle')
  useEffect(() => {
    if (status !== 'copied') return
    const timer = window.setTimeout(() => setStatus('idle'), COPY_FEEDBACK_MS)
    return () => window.clearTimeout(timer)
  }, [status])

  const copy = async () => {
    setStatus('copying')
    try {
      await navigator.clipboard.writeText(command)
      setStatus('copied')
    } catch {
      setStatus('failed')
    }
  }

  let buttonLabel = t.copy
  if (status === 'copying') buttonLabel = t.copying
  else if (status === 'copied') buttonLabel = t.copied
  else if (status === 'failed') buttonLabel = t.copyRetry

  return (
    <div className="portal-install-bar" aria-label={t.quickInstall}>
      <code className="portal-install-code" title={command}>
        <span aria-hidden="true">$ </span>{command}
      </code>
      <button
        type="button"
        className="portal-install-copy"
        onClick={() => { void copy() }}
        disabled={status === 'copying'}
        aria-label={t.copyInstall}
      >
        <PortalIcon name={status === 'copied' ? 'check' : 'clipboard'} size={14} />
        <span>{buttonLabel}</span>
      </button>
    </div>
  )
}

function PlatformOverview() {
  const t = usePortalCopy()
  return (
    <dl className="portal-client-platforms">
      {CLIENT_PLATFORM_GROUPS.map(group => <div className="portal-client-platform-group" key={group.label}>
        <dt><PortalIcon name={group.icon} size={18} /><span>{t[group.label]}</span></dt>
        <dd><ul>{group.platforms.map(platform => <li key={platform}>{platform}</li>)}</ul></dd>
      </div>)}
    </dl>
  )
}

function ReleaseAssetList({ manifest }: { readonly manifest: ReleaseDownloadsManifest }) {
  const t = usePortalCopy()
  const groups = groupReleaseAssets(manifest)
  return (
    <div className="portal-release-list">
      <div className="portal-release-heading">
        <span>{t.directDownloads}</span>
        <code>{manifest.version}</code>
      </div>
      <ul className="portal-release-assets">
        {groups.map(group => (
          <li key={group.key} className="portal-release-group">
            <span className="portal-release-group-label">{formatAssetLabel(t, group)}</span>
            <span className="portal-release-chips">
              {group.assets.map(asset => (
                <a
                  key={asset.filename}
                  className="portal-release-chip"
                  href={asset.href}
                  download={asset.filename}
                  aria-label={formatDownloadAction(t, asset, { includeArch: group.assets.length > 1 })}
                >
                  <span>{formatAssetChipLabel(asset, group.assets)}</span>
                  <PortalIcon name="download" size={13} />
                </a>
              ))}
            </span>
          </li>
        ))}
      </ul>
    </div>
  )
}
