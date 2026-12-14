import { PortalIcon } from '../PortalIcon'
import { PORTAL_LINKS } from '../navigation'
import { usePortalCopy } from '../locales/use-portal-copy'
import { QuickInstallBar } from './QuickInstallBar'
import { useOfficialDownloadsState } from './official-downloads'
import {
  buildQuickInstallCommand,
  detectVisitorEnvironment,
  featuredMacDownloads,
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  groupReleaseAssets,
  hasMultipleArchesForTarget,
  hasMultipleFormatsForAsset,
  isUnnotarizedMacImage,
  macInstallGuidance,
  selectDownloadTarget,
  type FeaturedMacDownloads,
  type MacInstallGuidance,
  type ReleaseAssetGroup,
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
  const macDownloads = featuredMacDownloads(target)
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
          {macDownloads.assets.length > 0 && releaseDownloads !== undefined && (
            <MacDownloads downloads={macDownloads} manifest={releaseDownloads}
              showChipHint={target?.kind === 'architecture-choice'} />
          )}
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

function AssetChipLabel({ asset, guidance, manifest }: {
  readonly asset: ReleaseDownloadAsset
  readonly guidance: MacInstallGuidance | undefined
  readonly manifest: ReleaseDownloadsManifest
}) {
  const t = usePortalCopy()
  const warnIndividually = guidance === 'warn-per-asset' && isUnnotarizedMacImage(asset)
  return (
    <span>
      {formatAssetChipLabel(asset, manifest.assets)}
      {warnIndividually && <> &middot; {t.macNotarizationLabel}</>}
    </span>
  )
}

function MacInstallGuide({ guidance, checksumsHref, placement }: {
  readonly guidance: MacInstallGuidance
  readonly checksumsHref: string
  readonly placement: 'featured' | 'list'
}) {
  const t = usePortalCopy()
  const warnings = {
    standard: undefined,
    'warn-group': t.macUnnotarized,
    'warn-per-asset': t.macMarkedUnnotarized,
  }
  const warning = warnings[guidance]
  const summary = placement === 'featured' ? t.macInstallTitle : warning
  if (summary === undefined) return null
  return (
    <div className="portal-mac-install">
      {placement === 'featured' && warning && <p>{warning}</p>}
      <details>
        <summary>{summary}<PortalIcon name="chevronDown" size={13} /></summary>
        <p>{t.macInstallSteps}</p>
        {warning && <p>{t.macFirstLaunch}</p>}
        <a className="portal-text-link" href={checksumsHref} download="SHA256SUMS">
          <PortalIcon name="download" size={13} /><span>{t.macChecksums}</span>
        </a>
      </details>
    </div>
  )
}

function MacDownloads({ downloads, manifest, showChipHint }: {
  readonly downloads: FeaturedMacDownloads
  readonly manifest: ReleaseDownloadsManifest
  readonly showChipHint: boolean
}) {
  const t = usePortalCopy()
  const { assets, guidance } = downloads
  return (
    <div className="portal-mac-choice" role="group" aria-label="macOS">
      <div className="portal-mac-heading"><span>macOS 13+</span>{showChipHint && <span>{t.macChipHint}</span>}</div>
      <div className="portal-mac-actions">
        {assets.map(asset => (
          <a key={asset.filename} className="portal-btn-primary portal-client-download"
            href={asset.href} download={asset.filename}
            aria-label={formatDownloadAction(t, asset, {
              includeArch: true, includeFormat: hasMultipleFormatsForAsset(manifest.assets, asset),
            })}>
            <PortalIcon name="download" size={16} />
            <AssetChipLabel asset={asset} guidance={guidance} manifest={manifest} />
          </a>
        ))}
      </div>
      {guidance && <MacInstallGuide guidance={guidance} checksumsHref={manifest.checksumsHref} placement="featured" />}
    </div>
  )
}

function ReleaseAssetList({ manifest, featured }: {
  readonly manifest: ReleaseDownloadsManifest
  readonly featured: FeaturedMacDownloads
}) {
  const t = usePortalCopy()
  const groups = groupReleaseAssets({ ...manifest, assets: manifest.assets.filter(asset => !featured.assets.includes(asset)) })
  if (groups.length === 0) return null
  return (
    <div className="portal-release-list">
      <div className="portal-release-heading">
        <span>{t.directDownloads}</span>
        <code>{manifest.version}</code>
      </div>
      <ul className="portal-release-assets">
        {groups.map(group => (
          <ReleaseAssetRow key={group.key} group={group} manifest={manifest} featuredGuidance={featured.guidance} />
        ))}
      </ul>
    </div>
  )
}

function ReleaseAssetRow({ group, manifest, featuredGuidance }: {
  readonly group: ReleaseAssetGroup
  readonly manifest: ReleaseDownloadsManifest
  readonly featuredGuidance: MacInstallGuidance | undefined
}) {
  const t = usePortalCopy()
  const guidance = macInstallGuidance(group.assets)
  const includeArch = hasMultipleArchesForTarget(manifest, group)
  // Keep the status next to every alternative, but explain the same first-launch restriction only once.
  const warningExplained = featuredGuidance === 'warn-group' || featuredGuidance === 'warn-per-asset'
  return (
    <li className="portal-release-group">
      <span className="portal-release-group-label">
        {formatAssetLabel(t, group)}
        {warningExplained && guidance === 'warn-group' && (
          <span className="portal-release-status">{t.macNotarizationLabel}</span>
        )}
      </span>
      <span className="portal-release-chips">
        {group.assets.map(asset => (
          <a key={asset.filename} className="portal-release-chip"
            href={asset.href} download={asset.filename}
            aria-label={formatDownloadAction(t, asset, {
              includeArch, includeFormat: hasMultipleFormatsForAsset(manifest.assets, asset),
            })}>
            <AssetChipLabel asset={asset} guidance={guidance} manifest={manifest} />
            <PortalIcon name="download" size={13} />
          </a>
        ))}
      </span>
      {!warningExplained && guidance && (
        <MacInstallGuide guidance={guidance} checksumsHref={manifest.checksumsHref} placement="list" />
      )}
    </li>
  )
}
