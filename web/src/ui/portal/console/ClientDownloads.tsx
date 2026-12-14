import { PortalIcon } from '../PortalIcon'
import { PORTAL_LINKS } from '../navigation'
import { usePortalCopy } from '../locales/use-portal-copy'
import { QuickInstallBar } from './QuickInstallBar'
import { useOfficialDownloadsState } from './official-downloads'
import {
  buildQuickInstallCommand,
  detectVisitorEnvironment,
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  groupReleaseAssets,
  hasMultipleArchesForTarget,
  hasMultipleFormatsForAsset,
  isUnnotarizedMacImage,
  selectDownloadTarget,
  type ReleaseDownloadAsset,
  type ReleaseDownloadsManifest,
} from './release-downloads'

const CLIENT_PLATFORM_GROUPS = [
  { label: 'desktopDevices', icon: 'monitor', platforms: ['Windows', 'macOS', 'Linux'] },
  { label: 'mobileDevices', icon: 'smartphone', platforms: ['Android', 'iOS'] },
] as const

const SKELETON_ROWS = ['windows', 'macos', 'linux'] as const

export function ClientDownloads() {
  const t = usePortalCopy()
  const downloadsState = useOfficialDownloadsState()
  const visitor = detectVisitorEnvironment()
  const isPending = downloadsState.status === 'idle' || downloadsState.status === 'loading'
  const releaseDownloads = downloadsState.status === 'ready' ? downloadsState.manifest : undefined
  const target = releaseDownloads === undefined
    ? undefined
    : selectDownloadTarget(releaseDownloads, visitor, {
        preferredKind: 'desktop',
        allowOtherKind: true,
      })
  const recommended = target?.kind === 'single' ? target.asset : undefined
  const otherDownloads = target?.kind === 'mac-choice' && releaseDownloads !== undefined
    ? { ...releaseDownloads, assets: releaseDownloads.assets.filter(asset => !target.assets.includes(asset)) }
    : releaseDownloads
  // Prefer the curl installer on macOS/Linux CLI-only releases to avoid browser
  // Gatekeeper quarantine while keeping direct archives one click below.
  const quickInstallCommand = releaseDownloads !== undefined && recommended?.kind === 'cli'
    ? buildQuickInstallCommand(visitor)
    : undefined

  return (
    <div className="portal-client-downloads" aria-busy={downloadsState.status === 'loading' || undefined}>
      <div className="portal-panel-heading">
        <h2>{t.clientsTitle}</h2>
        <p>{t.clientsDescription}</p>
      </div>
      {isPending ? (
        <ClientDownloadsSkeleton />
      ) : (
        <>
          {target?.kind === 'mac-choice' && <MacDownloadChoice assets={target.assets} />}
          {quickInstallCommand !== undefined && (
            <QuickInstallBar command={quickInstallCommand} />
          )}
          {quickInstallCommand === undefined && recommended !== undefined && releaseDownloads !== undefined && (
            <a className="portal-btn-primary portal-client-download" href={recommended.href} download={recommended.filename}>
              <PortalIcon name="download" size={18} />
              <span>
                {formatDownloadAction(t, recommended, {
                  includeArch: hasMultipleArchesForTarget(releaseDownloads, recommended),
                  includeFormat: hasMultipleFormatsForAsset(releaseDownloads.assets, recommended),
                })}
              </span>
            </a>
          )}
          {otherDownloads === undefined
            ? <PlatformOverview />
            : <ReleaseAssetList manifest={otherDownloads} />}
          {target === undefined && (
            <a className="portal-btn-primary portal-client-download" href={PORTAL_LINKS.releases}
              target="_blank" rel="noopener noreferrer">
              <PortalIcon name="download" size={18} />
              <span>{releaseDownloads === undefined ? t.downloadClient : t.allReleases}</span>
            </a>
          )}
        </>
      )}
      <div className="portal-client-resources">
        {(target !== undefined || isPending) && (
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

function ClientDownloadsSkeleton() {
  const t = usePortalCopy()
  return (
    <>
      <div className="portal-download-skeleton-cta" aria-hidden="true" />
      <div className="portal-release-list" aria-hidden="true">
        <div className="portal-release-heading">
          <span>{t.directDownloads}</span>
          <span className="portal-skeleton-bar portal-skeleton-version" />
        </div>
        <ul className="portal-release-assets">
          {SKELETON_ROWS.map(row => (
            <li key={row} className="portal-release-group">
              <span className="portal-skeleton-bar portal-skeleton-label" />
              <span className="portal-release-chips">
                <span className="portal-skeleton-bar portal-skeleton-chip" />
                <span className="portal-skeleton-bar portal-skeleton-chip" />
              </span>
            </li>
          ))}
        </ul>
      </div>
    </>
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

function MacDownloadChoice({ assets }: { readonly assets: readonly ReleaseDownloadAsset[] }) {
  const t = usePortalCopy()
  return (
    <div className="portal-mac-choice" role="group" aria-label="macOS">
      <div className="portal-mac-heading"><span>macOS 13+</span><span>{t.macChipHint}</span></div>
      <div className="portal-mac-actions">
        {assets.map(asset => (
          <a key={asset.filename} className="portal-btn-primary portal-client-download"
            href={asset.href} download={asset.filename}
            aria-label={formatDownloadAction(t, asset, {
              includeArch: true, includeFormat: hasMultipleFormatsForAsset(assets, asset),
            })}>
            <PortalIcon name="download" size={16} />
            <span>{formatAssetChipLabel(asset, assets)}</span>
          </a>
        ))}
      </div>
      <MacInstall assets={assets} />
    </div>
  )
}

function MacInstall({ assets }: { readonly assets: readonly ReleaseDownloadAsset[] }) {
  const t = usePortalCopy()
  if (!assets.some(asset => asset.filename.endsWith('.dmg'))) return null
  const unnotarized = assets.some(isUnnotarizedMacImage)
  return (
    <div className="portal-mac-install">
      {unnotarized && <p>{t.macUnnotarized}</p>}
      <details>
        <summary>{t.macInstallTitle}<PortalIcon name="chevronDown" size={13} /></summary>
        <p>{t.macInstallSteps}</p>
        {unnotarized && <p>{t.macFirstLaunch}</p>}
      </details>
    </div>
  )
}

function ReleaseAssetList({ manifest }: { readonly manifest: ReleaseDownloadsManifest }) {
  const t = usePortalCopy()
  const groups = groupReleaseAssets(manifest)
  if (groups.length === 0) return null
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
                  aria-label={formatDownloadAction(t, asset, {
                    includeArch: hasMultipleArchesForTarget(manifest, group),
                    includeFormat: hasMultipleFormatsForAsset(group.assets, asset),
                  })}
                >
                  <span>{formatAssetChipLabel(asset, group.assets)}</span>
                  <PortalIcon name="download" size={13} />
                </a>
              ))}
            </span>
            {group.platform === 'macos' && group.kind === 'desktop' && <MacInstall assets={group.assets} />}
          </li>
        ))}
      </ul>
    </div>
  )
}
