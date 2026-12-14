import {
  buildQuickInstallCommand,
  featuredMacDownloads,
  groupReleaseAssets,
  macInstallGuidance,
  selectDownloadTarget,
  type FeaturedMacDownloads,
  type MacInstallGuidance,
  type ReleaseAssetGroup,
  type ReleaseDownloadAsset,
  type ReleaseDownloadsManifest,
  type VisitorEnvironment,
} from './release-downloads'

type PrimaryDownload =
  | { kind: 'macos'; downloads: FeaturedMacDownloads; showChipHint: boolean }
  | { kind: 'quick-install'; command: string }
  | { kind: 'direct'; asset: ReleaseDownloadAsset }

export interface DownloadGroup extends ReleaseAssetGroup {
  readonly guidance: MacInstallGuidance | undefined
  readonly notice: 'guide' | 'status' | undefined
}

function primaryDownload(manifest: ReleaseDownloadsManifest, visitor: VisitorEnvironment): PrimaryDownload | undefined {
  const target = selectDownloadTarget(manifest, visitor, { preferredKind: 'desktop', allowOtherKind: true })
  if (!target) return undefined
  if (target.kind === 'architecture-choice' || target.asset.format === 'dmg') {
    return { kind: 'macos', downloads: featuredMacDownloads(target), showChipHint: target.kind === 'architecture-choice' }
  }
  const command = target.asset.kind === 'cli' ? buildQuickInstallCommand(visitor) : undefined
  return command ? { kind: 'quick-install', command } : { kind: 'direct', asset: target.asset }
}

function groupNotice(guidance: MacInstallGuidance | undefined, warned: boolean): DownloadGroup['notice'] {
  if (guidance === 'warn-group') return warned ? 'status' : 'guide'
  if (guidance === 'warn-per-asset' && !warned) return 'guide'
  return undefined
}

export function planClientDownloads(manifest: ReleaseDownloadsManifest, visitor: VisitorEnvironment) {
  const primary = primaryDownload(manifest, visitor)
  const featured = primary?.kind === 'macos' ? primary.downloads : undefined
  const assets = manifest.assets.filter(asset => !featured?.assets.includes(asset))
  const warned = featured?.guidance === 'warn-group' || featured?.guidance === 'warn-per-asset'
  const groups: DownloadGroup[] = groupReleaseAssets({ ...manifest, assets }).map(group => {
    const guidance = macInstallGuidance(group.assets)
    // A repeated warning can collapse to a status label, but alternatives must remain identifiable.
    return {
      ...group,
      guidance,
      notice: groupNotice(guidance, warned),
    }
  })
  return { primary, groups }
}
