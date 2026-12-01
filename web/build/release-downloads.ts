export interface HostedInstallerEnv {
  readonly WIND_OFFICIAL_DOWNLOADS?: string
  readonly WIND_RELEASE_INSTALLER_DOWNLOAD_BASE?: string
}

const SAFE_DOWNLOAD_BASE_PATTERN = /^https:\/\/[A-Za-z0-9._-]+(?:\/[A-Za-z0-9._/-]*)?$/
const DEFAULT_DOWNLOAD_BASE_PLACEHOLDER = 'DEFAULT_DOWNLOAD_BASE=""'

export const HOSTED_INSTALLER_DOWNLOAD_BASE = 'https://ws.ourworld.top/downloads'

export function resolveOfficialDownloadsEnabled(env: HostedInstallerEnv): boolean {
  const configured = normalizeEnvValue(env.WIND_OFFICIAL_DOWNLOADS)
  if (configured === undefined || configured === 'false') return false
  if (configured === 'true') return true
  throw new Error(`WIND_OFFICIAL_DOWNLOADS must be "true" or "false" (got: ${configured}).`)
}

export function resolveHostedInstallerDownloadBase(env: HostedInstallerEnv): string {
  const configured = normalizeEnvValue(env.WIND_RELEASE_INSTALLER_DOWNLOAD_BASE)
  const base = trimTrailingSlashes(configured ?? HOSTED_INSTALLER_DOWNLOAD_BASE)
  if (!SAFE_DOWNLOAD_BASE_PATTERN.test(base)) {
    throw new Error(`Invalid download base URL for hosted installer: ${configured ?? HOSTED_INSTALLER_DOWNLOAD_BASE}`)
  }
  return base
}

export function renderHostedInstallerScript(
  source: string,
  downloadBase: string = HOSTED_INSTALLER_DOWNLOAD_BASE,
): string {
  const normalizedBase = trimTrailingSlashes(downloadBase)
  if (!SAFE_DOWNLOAD_BASE_PATTERN.test(normalizedBase)) {
    throw new Error(`Invalid download base URL for hosted installer: ${downloadBase}`)
  }
  if (!source.includes(DEFAULT_DOWNLOAD_BASE_PLACEHOLDER)) {
    throw new Error('get-wind.sh is missing DEFAULT_DOWNLOAD_BASE placeholder.')
  }
  // Keep version resolution dynamic via <base>/latest so saved or cached copies
  // always follow the mirror's active release and --base-url overrides work cleanly.
  return source.replace(DEFAULT_DOWNLOAD_BASE_PLACEHOLDER, `DEFAULT_DOWNLOAD_BASE="${normalizedBase}"`)
}

function normalizeEnvValue(value: string | undefined): string | undefined {
  const trimmed = value?.trim()
  return trimmed === undefined || trimmed.length === 0 ? undefined : trimmed
}

function trimTrailingSlashes(value: string): string {
  let end = value.length
  while (end > 0 && value.charCodeAt(end - 1) === 47) end -= 1
  return value.slice(0, end)
}
