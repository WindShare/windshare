export type ReleaseDownloadKind = 'desktop' | 'cli'
export type ReleaseDownloadPlatform = 'windows' | 'macos' | 'linux'
export type ReleaseDownloadArch = 'amd64' | 'arm64'

export interface ReleaseDownloadAsset {
  readonly kind: ReleaseDownloadKind
  readonly platform: ReleaseDownloadPlatform
  readonly arch: ReleaseDownloadArch
  readonly filename: string
  readonly href: string
}

export interface ReleaseDownloadsManifest {
  readonly version: string
  readonly assets: readonly ReleaseDownloadAsset[]
}

export interface ReleaseAssetGroup {
  readonly key: string
  readonly kind: ReleaseDownloadKind
  readonly platform: ReleaseDownloadPlatform
  readonly assets: readonly ReleaseDownloadAsset[]
}

export interface VisitorEnvironment {
  readonly platform: ReleaseDownloadPlatform | undefined
  readonly arch: ReleaseDownloadArch | undefined
}

export interface VisitorEnvironmentInput {
  readonly userAgent?: string
  readonly platform?: string
  readonly userAgentDataPlatform?: string
}

export interface DownloadCopy {
  readonly downloadDesktopTarget: string
  readonly downloadCliTarget: string
  readonly assetCliLabel: string
}

declare global {
  const __WIND_RELEASE_DOWNLOADS__: ReleaseDownloadsManifest | undefined
}

const DEFAULT_INSTALL_ORIGIN = 'https://ws.ourworld.top'
const SAFE_INSTALL_ORIGIN = /^https?:\/\/[A-Za-z0-9.:-]+$/u
const MOBILE_PATTERN = /android|iphone|ipad|ipod|mobile/i
const WINDOWS_PATTERN = /win/i
const MACOS_PATTERN = /mac|darwin/i
const LINUX_PATTERN = /linux|x11/i
const ARM64_PATTERN = /arm64|aarch64/i
const AMD64_PATTERN = /x86_64|x64|win64|wow64|amd64/i

const PLATFORM_LABELS: Readonly<Record<ReleaseDownloadPlatform, string>> = {
  windows: 'Windows',
  macos: 'macOS',
  linux: 'Linux',
}

const ARCH_LABELS: Readonly<Record<ReleaseDownloadArch, string>> = {
  amd64: 'x64',
  arm64: 'ARM64',
}

interface NavigatorWithUAData extends Navigator {
  readonly userAgentData?: { readonly platform?: string }
}

export function getReleaseDownloads(): ReleaseDownloadsManifest | undefined {
  return typeof __WIND_RELEASE_DOWNLOADS__ === 'undefined' ? undefined : __WIND_RELEASE_DOWNLOADS__
}

export function detectVisitorEnvironment(source?: VisitorEnvironmentInput): VisitorEnvironment {
  const input = source ?? readNavigatorEnvironment()
  const userAgent = input.userAgent ?? ''
  const platformText = `${input.userAgentDataPlatform ?? ''} ${input.platform ?? ''} ${userAgent}`
  // Mobile browsers often include "Linux" (Android) or "Mac OS X" (iOS) in userAgent;
  // bail out first so mobile visitors are never offered a desktop/CLI binary.
  if (MOBILE_PATTERN.test(platformText)) {
    return { platform: undefined, arch: undefined }
  }
  const platform = detectDesktopPlatform(platformText)
  return { platform, arch: detectArch(userAgent) }
}

export function selectRecommendedAsset(
  manifest: ReleaseDownloadsManifest,
  visitor: VisitorEnvironment,
  options: { readonly preferredKind: ReleaseDownloadKind; readonly allowOtherKind: boolean },
): ReleaseDownloadAsset | undefined {
  if (visitor.platform === undefined) return undefined
  const forPlatform = manifest.assets.filter(asset => asset.platform === visitor.platform)
  if (forPlatform.length === 0) return undefined
  const preferred = forPlatform.filter(asset => asset.kind === options.preferredKind)
  const preferredMatch = pickByArch(preferred, visitor.arch)
  if (preferredMatch !== undefined) return preferredMatch
  if (!options.allowOtherKind) return undefined
  return pickByArch(forPlatform, visitor.arch)
}

export function groupReleaseAssets(manifest: ReleaseDownloadsManifest): readonly ReleaseAssetGroup[] {
  const groups: {
    readonly key: string
    readonly kind: ReleaseDownloadKind
    readonly platform: ReleaseDownloadPlatform
    readonly assets: ReleaseDownloadAsset[]
  }[] = []
  const byKey = new Map<string, (typeof groups)[number]>()
  for (const asset of manifest.assets) {
    const key = `${asset.kind}:${asset.platform}`
    const existing = byKey.get(key)
    if (existing !== undefined) {
      existing.assets.push(asset)
      continue
    }
    const created = { key, kind: asset.kind, platform: asset.platform, assets: [asset] }
    byKey.set(key, created)
    groups.push(created)
  }
  return groups
}

export function hasMultipleArchesForTarget(
  manifest: ReleaseDownloadsManifest,
  target: Pick<ReleaseDownloadAsset, 'kind' | 'platform'>,
): boolean {
  const arches = new Set<ReleaseDownloadArch>()
  for (const asset of manifest.assets) {
    if (asset.kind === target.kind && asset.platform === target.platform) {
      arches.add(asset.arch)
      if (arches.size > 1) return true
    }
  }
  return false
}

export function buildQuickInstallCommand(
  visitor: VisitorEnvironment,
  origin?: string,
): string | undefined {
  if (visitor.platform !== 'macos' && visitor.platform !== 'linux') return undefined
  const resolvedOrigin = normalizeInstallOrigin(origin) ?? readWindowOrigin() ?? DEFAULT_INSTALL_ORIGIN
  return `curl -fsSL ${resolvedOrigin}/get-wind.sh | sh`
}

export function formatDownloadAction(
  copy: DownloadCopy,
  asset: ReleaseDownloadAsset,
  options?: { readonly includeArch?: boolean },
): string {
  const template = asset.kind === 'desktop' ? copy.downloadDesktopTarget : copy.downloadCliTarget
  const base = template.replace('{platform}', PLATFORM_LABELS[asset.platform])
  return options?.includeArch === true ? `${base} (${ARCH_LABELS[asset.arch]})` : base
}

export function formatAssetLabel(copy: DownloadCopy, asset: Pick<ReleaseDownloadAsset, 'kind' | 'platform'>): string {
  const platform = PLATFORM_LABELS[asset.platform]
  return asset.kind === 'desktop' ? platform : copy.assetCliLabel.replace('{platform}', platform)
}

export function formatArchLabel(arch: ReleaseDownloadArch): string {
  return ARCH_LABELS[arch]
}

export function formatAssetChipLabel(
  asset: ReleaseDownloadAsset,
  siblings: readonly ReleaseDownloadAsset[],
): string {
  const archLabel = ARCH_LABELS[asset.arch]
  const sameArchCount = siblings.filter(candidate => candidate.arch === asset.arch).length
  if (sameArchCount <= 1) return archLabel
  const extension = extractDisplayExtension(asset.filename)
  return extension === undefined ? archLabel : `${archLabel} · ${extension}`
}

function extractDisplayExtension(filename: string): string | undefined {
  const lower = filename.toLowerCase()
  if (lower.endsWith('.tar.gz')) return 'tar.gz'
  const dotIndex = lower.lastIndexOf('.')
  if (dotIndex <= 0 || dotIndex === lower.length - 1) return undefined
  return lower.slice(dotIndex + 1)
}

function normalizeInstallOrigin(origin: string | undefined): string | undefined {
  if (origin === undefined) return undefined
  const trimmed = origin.trim()
  let end = trimmed.length
  while (end > 0 && trimmed.charCodeAt(end - 1) === 47) end -= 1
  const normalized = trimmed.slice(0, end)
  return SAFE_INSTALL_ORIGIN.test(normalized) ? normalized : undefined
}

function readWindowOrigin(): string | undefined {
  if (typeof window === 'undefined') return undefined
  if (window.location.protocol !== 'https:' && window.location.protocol !== 'http:') return undefined
  return normalizeInstallOrigin(window.location.origin)
}

function readNavigatorEnvironment(): VisitorEnvironmentInput {
  if (typeof navigator === 'undefined') return {}
  const nav = navigator as NavigatorWithUAData
  const userAgentDataPlatform = nav.userAgentData?.platform
  return {
    userAgent: nav.userAgent,
    platform: nav.platform,
    ...(userAgentDataPlatform === undefined ? {} : { userAgentDataPlatform }),
  }
}

function detectDesktopPlatform(text: string): ReleaseDownloadPlatform | undefined {
  if (WINDOWS_PATTERN.test(text)) return 'windows'
  if (MACOS_PATTERN.test(text)) return 'macos'
  if (LINUX_PATTERN.test(text)) return 'linux'
  return undefined
}

function detectArch(userAgent: string): ReleaseDownloadArch | undefined {
  if (ARM64_PATTERN.test(userAgent)) return 'arm64'
  if (AMD64_PATTERN.test(userAgent)) return 'amd64'
  return undefined
}

function pickByArch(
  candidates: readonly ReleaseDownloadAsset[],
  arch: ReleaseDownloadArch | undefined,
): ReleaseDownloadAsset | undefined {
  // Never guess across architectures once the visitor's architecture is known:
  // callers fall back to the full asset list and releases/source links instead
  // of handing out a binary that cannot execute on the host.
  if (arch === undefined) return candidates[0]
  return candidates.find(asset => asset.arch === arch)
}
