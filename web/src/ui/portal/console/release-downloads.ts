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
  readonly macNotarizationLabel: string
}

declare global {
  const __WIND_OFFICIAL_DOWNLOADS__: boolean | undefined
}

const DOWNLOADS_ROUTE_PREFIX = '/downloads'
// Match release-ref.sh and relay-native/build.rs: canonical vX.Y.Z without leading zeroes.
const RELEASE_VERSION_PATTERN = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/
const SAFE_ASSET_NAME_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/
const MAX_MANIFEST_FILES = 128

const DEFAULT_INSTALL_ORIGIN = 'https://ws.ourworld.top'
const SAFE_INSTALL_ORIGIN = /^https?:\/\/[A-Za-z0-9.:-]+$/u
const MOBILE_PATTERN = /android|iphone|ipad|ipod|mobile/i
const WINDOWS_PATTERN = /\bwin/i
const MACOS_PATTERN = /mac|darwin/i
const LINUX_PATTERN = /linux|x11/i
const ARM64_PATTERN = /arm64|aarch64/i
const AMD64_PATTERN = /x86_64|x64|win64|wow64|amd64/i

const UNNOTARIZED_DMG_SUFFIX = '-unnotarized.dmg'
const DESKTOP_ARCHIVE_EXTENSIONS = new Set([
  'msi', 'exe', 'msix', 'dmg', 'appimage', 'deb', 'rpm', 'zip', 'tar.gz',
])
const CLI_ARCHIVE_EXTENSIONS = new Set(['zip', 'tar.gz'])

const PLATFORM_ALIASES: Readonly<Record<string, ReleaseDownloadPlatform>> = {
  windows: 'windows',
  darwin: 'macos',
  macos: 'macos',
  linux: 'linux',
}

const ARCH_ALIASES: Readonly<Record<string, ReleaseDownloadArch>> = {
  amd64: 'amd64',
  x64: 'amd64',
  x86_64: 'amd64',
  arm64: 'arm64',
  aarch64: 'arm64',
}

const KIND_PRIORITY: Readonly<Record<ReleaseDownloadKind, number>> = { desktop: 0, cli: 1 }
const PLATFORM_PRIORITY: Readonly<Record<ReleaseDownloadPlatform, number>> = { windows: 0, macos: 1, linux: 2 }
// macOS browsers freeze User-Agent as "Intel Mac OS X", hiding CPU architecture;
// prefer Apple Silicon (arm64) first for macOS while keeping amd64 first elsewhere.
const PLATFORM_ARCH_PRIORITY: Readonly<Record<ReleaseDownloadPlatform, Readonly<Record<ReleaseDownloadArch, number>>>> = {
  windows: { amd64: 0, arm64: 1 },
  macos: { arm64: 0, amd64: 1 },
  linux: { amd64: 0, arm64: 1 },
}
const EXTENSION_PRIORITY: Readonly<Record<string, number>> = {
  msi: 0, exe: 1, msix: 2, dmg: 3, appimage: 4, deb: 5, rpm: 6, zip: 7, 'tar.gz': 8,
}

const PLATFORM_LABELS: Readonly<Record<ReleaseDownloadPlatform, string>> = {
  windows: 'Windows',
  macos: 'macOS',
  linux: 'Linux',
}

const ARCH_LABELS: Readonly<Record<ReleaseDownloadArch, string>> = {
  amd64: 'x64',
  arm64: 'ARM64',
}

function architectureLabel(asset: ReleaseDownloadAsset): string {
  if (asset.kind === 'desktop' && asset.platform === 'macos') {
    return asset.arch === 'arm64' ? 'Apple Silicon' : 'Intel'
  }
  return ARCH_LABELS[asset.arch]
}

interface NavigatorWithUAData extends Navigator {
  readonly userAgentData?: { readonly platform?: string }
}

export function isOfficialDownloadsEnabled(): boolean {
  return typeof __WIND_OFFICIAL_DOWNLOADS__ === 'boolean' && __WIND_OFFICIAL_DOWNLOADS__
}

export function collectReleaseDownloads(
  version: string,
  filenames: readonly string[],
): ReleaseDownloadsManifest {
  if (!RELEASE_VERSION_PATTERN.test(version)) {
    throw new Error(`Invalid release version for downloads manifest: ${version}`)
  }
  const seen = new Set<string>()
  const assets: ReleaseDownloadAsset[] = []
  for (const filename of filenames) {
    if (seen.has(filename)) continue
    const parsed = parseReleaseDownloadAsset(version, filename)
    if (parsed === undefined) continue
    seen.add(filename)
    assets.push(parsed)
  }
  assets.sort(compareReleaseAssets)
  if (assets.length === 0) {
    throw new Error(`No client download assets found for release ${version}.`)
  }
  return { version, assets }
}

export function parseReleaseDownloadsPayload(raw: unknown): ReleaseDownloadsManifest | undefined {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return undefined
  const record = raw as Record<string, unknown>
  if (typeof record.version !== 'string' || !RELEASE_VERSION_PATTERN.test(record.version)) {
    return undefined
  }
  if (!Array.isArray(record.files) || record.files.length === 0 || record.files.length > MAX_MANIFEST_FILES) {
    return undefined
  }
  const filenames: string[] = []
  for (const entry of record.files) {
    if (typeof entry !== 'string') return undefined
    filenames.push(entry)
  }
  try {
    return collectReleaseDownloads(record.version, filenames)
  } catch {
    return undefined
  }
}

export function parseReleaseDownloadAsset(
  version: string,
  filename: string,
): ReleaseDownloadAsset | undefined {
  if (!SAFE_ASSET_NAME_PATTERN.test(filename) || filename === '.' || filename === '..') {
    return undefined
  }
  const desktopPrefix = `windshare-desktop-${version}-`
  const cliPrefix = `windshare-${version}-`
  let kind: ReleaseDownloadKind
  let remainder: string
  if (filename.startsWith(desktopPrefix)) {
    kind = 'desktop'
    remainder = filename.slice(desktopPrefix.length)
  } else if (filename.startsWith(cliPrefix)) {
    kind = 'cli'
    remainder = filename.slice(cliPrefix.length)
  } else {
    return undefined
  }
  const target = parseTargetAndExtension(remainder, kind)
  if (target === undefined) return undefined
  return {
    kind,
    platform: target.platform,
    arch: target.arch,
    filename,
    href: `${DOWNLOADS_ROUTE_PREFIX}/${version}/${filename}`,
  }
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

interface DownloadPreference {
  readonly preferredKind: ReleaseDownloadKind
  readonly allowOtherKind: boolean
}

type DownloadTarget =
  | { readonly kind: 'single'; readonly asset: ReleaseDownloadAsset }
  | { readonly kind: 'mac-choice'; readonly assets: readonly ReleaseDownloadAsset[] }

export function selectDownloadTarget(
  manifest: ReleaseDownloadsManifest,
  visitor: VisitorEnvironment,
  options: DownloadPreference,
): DownloadTarget | undefined {
  const compatible = manifest.assets.filter(asset =>
    asset.platform === visitor.platform && (visitor.arch === undefined || asset.arch === visitor.arch))
  const asset = compatible.find(candidate => candidate.kind === options.preferredKind)
    ?? (options.allowOtherKind ? compatible[0] : undefined)
  if (asset === undefined) return undefined
  // A frozen Mac UA cannot distinguish Intel from Apple silicon. Even a single
  // published desktop build must identify its CPU before the visitor clicks.
  if (asset.platform === 'macos' && asset.kind === 'desktop' && visitor.arch === undefined) {
    return { kind: 'mac-choice', assets: compatible.filter(candidate => candidate.kind === 'desktop') }
  }
  return { kind: 'single', asset }
}

export function selectRecommendedAsset(
  manifest: ReleaseDownloadsManifest,
  visitor: VisitorEnvironment,
  options: DownloadPreference,
): ReleaseDownloadAsset | undefined {
  const target = selectDownloadTarget(manifest, visitor, options)
  return target?.kind === 'single' ? target.asset : undefined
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

export function hasMultipleFormatsForAsset(
  assets: readonly ReleaseDownloadAsset[],
  asset: Pick<ReleaseDownloadAsset, 'kind' | 'platform' | 'arch'>,
): boolean {
  const formats = new Set<string>()
  for (const candidate of assets) {
    if (
      candidate.kind === asset.kind
      && candidate.platform === asset.platform
      && candidate.arch === asset.arch
    ) {
      const extension = extractArchiveExtension(candidate.filename, candidate.kind)
      if (extension !== undefined) {
        formats.add(extension)
        if (formats.size > 1) return true
      }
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
  options?: { readonly includeArch?: boolean; readonly includeFormat?: boolean },
): string {
  const template = asset.kind === 'desktop' ? copy.downloadDesktopTarget : copy.downloadCliTarget
  const base = template.replace('{platform}', PLATFORM_LABELS[asset.platform])
  const qualifiers: string[] = []
  if (options?.includeArch === true) qualifiers.push(architectureLabel(asset))
  if (options?.includeFormat === true) {
    const extension = extractArchiveExtension(asset.filename, asset.kind)
    if (extension !== undefined) qualifiers.push(extension)
  }
  if (isUnnotarizedMacImage(asset)) qualifiers.push(copy.macNotarizationLabel)
  return qualifiers.length > 0 ? `${base} (${qualifiers.join(' · ')})` : base
}

export function formatAssetLabel(copy: DownloadCopy, asset: Pick<ReleaseDownloadAsset, 'kind' | 'platform'>): string {
  const platform = PLATFORM_LABELS[asset.platform]
  return asset.kind === 'desktop' ? platform : copy.assetCliLabel.replace('{platform}', platform)
}

export function formatAssetChipLabel(
  asset: ReleaseDownloadAsset,
  siblings: readonly ReleaseDownloadAsset[],
): string {
  const archLabel = architectureLabel(asset)
  if (!hasMultipleFormatsForAsset(siblings, asset)) return archLabel
  const extension = extractArchiveExtension(asset.filename, asset.kind)
  return extension === undefined ? archLabel : `${archLabel} · ${extension}`
}

export function isUnnotarizedMacImage(asset: ReleaseDownloadAsset): boolean {
  return asset.filename.toLowerCase().endsWith(UNNOTARIZED_DMG_SUFFIX)
}

function parseTargetAndExtension(
  remainder: string,
  kind: ReleaseDownloadKind,
): { readonly platform: ReleaseDownloadPlatform; readonly arch: ReleaseDownloadArch } | undefined {
  const normalized = remainder.toLowerCase()
  const extension = extractArchiveExtension(normalized, kind)
  if (extension === undefined) return undefined
  const unnotarized = normalized.endsWith(UNNOTARIZED_DMG_SUFFIX)
  if (unnotarized && (kind !== 'desktop' || !normalized.startsWith('darwin-'))) return undefined
  const stem = normalized.slice(0, unnotarized ? -UNNOTARIZED_DMG_SUFFIX.length : -extension.length - 1)
  const parts = stem.split('-')
  if (parts.length !== 2) return undefined
  const [rawPlatform, rawArch] = parts
  const platform = rawPlatform === undefined ? undefined : PLATFORM_ALIASES[rawPlatform]
  const arch = rawArch === undefined ? undefined : ARCH_ALIASES[rawArch]
  if (platform === undefined || arch === undefined) return undefined
  return { platform, arch }
}

function extractArchiveExtension(
  filename: string,
  kind: ReleaseDownloadKind,
): string | undefined {
  const lowercaseName = filename.toLowerCase()
  let extension: string | undefined
  if (lowercaseName.length > '.tar.gz'.length && lowercaseName.endsWith('.tar.gz')) {
    extension = 'tar.gz'
  } else {
    const dotIndex = lowercaseName.lastIndexOf('.')
    if (dotIndex <= 0 || dotIndex === lowercaseName.length - 1) return undefined
    extension = lowercaseName.slice(dotIndex + 1)
  }
  const allowedExtensions = kind === 'desktop' ? DESKTOP_ARCHIVE_EXTENSIONS : CLI_ARCHIVE_EXTENSIONS
  return allowedExtensions.has(extension) ? extension : undefined
}

function compareReleaseAssets(left: ReleaseDownloadAsset, right: ReleaseDownloadAsset): number {
  return (KIND_PRIORITY[left.kind] - KIND_PRIORITY[right.kind])
    || (PLATFORM_PRIORITY[left.platform] - PLATFORM_PRIORITY[right.platform])
    || (PLATFORM_ARCH_PRIORITY[left.platform][left.arch] - PLATFORM_ARCH_PRIORITY[right.platform][right.arch])
    || (extensionRank(left) - extensionRank(right))
    || left.filename.localeCompare(right.filename)
}

function extensionRank(asset: ReleaseDownloadAsset): number {
  const extension = extractArchiveExtension(asset.filename, asset.kind)
  if (extension === undefined) return Number.MAX_SAFE_INTEGER
  return EXTENSION_PRIORITY[extension] ?? Number.MAX_SAFE_INTEGER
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
