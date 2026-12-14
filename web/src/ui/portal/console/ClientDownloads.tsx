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
  const single = target?.kind === 'single' ? target.asset : undefined
  const choices = target?.kind === 'architecture-choice' ? target.assets : undefined
  const macDownloads = choices ?? (single?.format === 'dmg' ? [single] : [])
  // Unix CLI downloads keep the native installer shortcut even on CLI-only releases.
  const quickInstallCommand = single?.kind === 'cli' ? buildQuickInstallCommand(visitor) : undefined
  const directDownload = quickInstallCommand === undefined && single?.format !== 'dmg' ? single : undefined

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
          {macDownloads.length > 0 && <MacDownloads assets={macDownloads} showChipHint={visitor.arch === undefined} />}
          {quickInstallCommand !== undefined && (
            <QuickInstallBar command={quickInstallCommand} />
          )}
          {directDownload !== undefined && releaseDownloads !== undefined && (
            <a className="portal-btn-primary portal-client-download" href={directDownload.href} download={directDownload.filename}>
              <PortalIcon name="download" size={18} />
              <span>
                {formatDownloadAction(t, directDownload, {
                  includeArch: hasMultipleArchesForTarget(releaseDownloads, directDownload),
                  includeFormat: hasMultipleFormatsForAsset(releaseDownloads.assets, directDownload),
                })}
              </span>
            </a>
          )}
          {releaseDownloads === undefined
            ? <PlatformOverview />
            : <ReleaseAssetList manifest={releaseDownloads} featured={macDownloads} />}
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

function MacDownloads({ assets, showChipHint }: {
  readonly assets: readonly ReleaseDownloadAsset[]
  readonly showChipHint: boolean
}) {
  const t = usePortalCopy()
  return (
    <div className="portal-mac-choice" role="group" aria-label="macOS">
      <div className="portal-mac-heading"><span>macOS 13+</span>{showChipHint && <span>{t.macChipHint}</span>}</div>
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
  if (!assets.some(asset => asset.format === 'dmg')) return null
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

function ReleaseAssetList({ manifest, featured }: {
  readonly manifest: ReleaseDownloadsManifest
  readonly featured: readonly ReleaseDownloadAsset[]
}) {
  const t = usePortalCopy()
  const groups = groupReleaseAssets({ ...manifest, assets: manifest.assets.filter(asset => !featured.includes(asset)) })
  const warnedAboutMac = featured.some(isUnnotarizedMacImage)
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
            <span className="portal-release-group-label">
              {formatAssetLabel(t, group)}
              {!warnedAboutMac && group.assets.some(isUnnotarizedMacImage) && (
                <span className="portal-release-status">{t.macNotarizationLabel}</span>
              )}
            </span>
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
          </li>
        ))}
      </ul>
    </div>
  )
}
