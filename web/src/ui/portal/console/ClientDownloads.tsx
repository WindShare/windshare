import { useEffect, useState } from 'react'
import { createDownloadVisitor } from './download-visitor'
import { planClientDownloads, type DownloadGroup } from './download-options'
import { PortalIcon } from '../PortalIcon'
import { PORTAL_LINKS } from '../navigation'
import { usePortalCopy } from '../locales/use-portal-copy'
import { QuickInstallBar } from './QuickInstallBar'
import { useOfficialDownloadsState } from './official-downloads'
import {
  formatAssetChipLabel,
  formatAssetLabel,
  formatDownloadAction,
  hasMultipleArchesForTarget,
  hasMultipleFormatsForAsset,
  isUnnotarizedMacImage,
  type FeaturedMacDownloads,
  type MacInstallGuidance,
  type ReleaseDownloadAsset,
  type ReleaseDownloadsManifest,
  type VisitorEnvironment,
} from './release-downloads'

const CLIENT_PLATFORM_GROUPS = [
  { label: 'desktopDevices', icon: 'monitor', platforms: ['Windows', 'macOS', 'Linux'] },
  { label: 'mobileDevices', icon: 'smartphone', platforms: ['Android', 'iOS'] },
] as const

const SKELETON_ROWS = ['windows', 'macos', 'linux'] as const

function useDownloadVisitor(active: boolean, manifest: ReleaseDownloadsManifest | undefined) {
  const [source] = useState(() => createDownloadVisitor())
  const [resolved, setResolved] = useState<VisitorEnvironment>()
  const needsChip = source.resolve !== undefined && manifest?.assets.some(asset => asset.format === 'dmg')
  useEffect(() => {
    if (active && needsChip && !resolved) void source.resolve?.().then(setResolved)
  }, [active, needsChip, resolved, source])
  return needsChip ? resolved : source.visitor
}

export function ClientDownloads({ active }: { readonly active: boolean }) {
  const t = usePortalCopy()
  const downloadsState = useOfficialDownloadsState()
  const releaseDownloads = downloadsState.status === 'ready' ? downloadsState.manifest : undefined
  const visitor = useDownloadVisitor(active, releaseDownloads)
  const isPending = downloadsState.status === 'idle' || downloadsState.status === 'loading' || !visitor
  const options = releaseDownloads && visitor ? planClientDownloads(releaseDownloads, visitor) : undefined
  const primary = options?.primary
  const directDownload = primary?.kind === 'direct' ? primary.asset : undefined

  return (
    <div className="portal-client-downloads" aria-busy={isPending || undefined}>
      <div className="portal-panel-heading">
        <h2>{t.clientsTitle}</h2>
        <p>{t.clientsDescription}</p>
      </div>
      {isPending ? (
        <ClientDownloadsSkeleton />
      ) : (
        <>
          {primary?.kind === 'macos' && releaseDownloads !== undefined && (
            <MacDownloads downloads={primary.downloads} manifest={releaseDownloads}
              showChipHint={primary.showChipHint} />
          )}
          {primary?.kind === 'quick-install' && (
            <QuickInstallBar command={primary.command} />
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
            : <ReleaseAssetList manifest={releaseDownloads} groups={options?.groups ?? []} />}
          {primary === undefined && (
            <a className="portal-btn-primary portal-client-download" href={PORTAL_LINKS.releases}
              target="_blank" rel="noopener noreferrer">
              <PortalIcon name="download" size={18} />
              <span>{releaseDownloads === undefined ? t.downloadClient : t.allReleases}</span>
            </a>
          )}
        </>
      )}
      <div className="portal-client-resources">
        {(primary !== undefined || isPending) && (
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

function ReleaseAssetList({ manifest, groups }: {
  readonly manifest: ReleaseDownloadsManifest
  readonly groups: readonly DownloadGroup[]
}) {
  const t = usePortalCopy()
  if (groups.length === 0) return null
  return (
    <div className="portal-release-list">
      <div className="portal-release-heading">
        <span>{t.directDownloads}</span>
        <code>{manifest.version}</code>
      </div>
      <ul className="portal-release-assets">
        {groups.map(group => (
          <ReleaseAssetRow key={group.key} group={group} manifest={manifest} />
        ))}
      </ul>
    </div>
  )
}

function ReleaseAssetRow({ group, manifest }: {
  readonly group: DownloadGroup
  readonly manifest: ReleaseDownloadsManifest
}) {
  const t = usePortalCopy()
  const includeArch = hasMultipleArchesForTarget(manifest, group)
  const { guidance } = group
  return (
    <li className="portal-release-group">
      <span className="portal-release-group-label">
        {formatAssetLabel(t, group)}
        {group.notice === 'status' && (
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
      {group.notice === 'guide' && guidance && (
        <MacInstallGuide guidance={guidance} checksumsHref={manifest.checksumsHref} placement="list" />
      )}
    </li>
  )
}
