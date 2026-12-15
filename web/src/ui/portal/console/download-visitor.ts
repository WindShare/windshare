import type { ReleaseDownloadArch, ReleaseDownloadPlatform, VisitorEnvironment } from './release-downloads'

export interface VisitorEnvironmentInput {
  readonly userAgent?: string
  readonly platform?: string
  readonly userAgentDataPlatform?: string
}

const MOBILE_PATTERN = /android|iphone|ipad|ipod|mobile/i
const WINDOWS_PATTERN = /\bwin/i
const MACOS_PATTERN = /mac|darwin/i
const LINUX_PATTERN = /linux|x11/i
const ARM64_PATTERN = /arm64|aarch64/i
const AMD64_PATTERN = /x86_64|x64|win64|wow64|amd64/i

// A slow or restricted browser must never hold up the choice of installers.
const CHIP_LOOKUP_TIMEOUT_MS = 250

interface ClientHints {
  readonly platform?: string
  getHighEntropyValues?(names: string[]): Promise<{ architecture?: string; bitness?: string }>
}

function browserHints(): ClientHints | undefined {
  if (typeof navigator === 'undefined') return undefined
  return (navigator as Navigator & { userAgentData?: ClientHints }).userAgentData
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

async function resolveMacChip(visitor: VisitorEnvironment, hints: ClientHints): Promise<VisitorEnvironment> {
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    const result = await Promise.race([
      hints.getHighEntropyValues?.(['architecture', 'bitness']),
      new Promise<undefined>(resolve => { timer = setTimeout(() => resolve(undefined), CHIP_LOOKUP_TIMEOUT_MS) }),
    ])
    if (result?.bitness !== '64') return visitor
    if (result.architecture === 'arm') return { ...visitor, arch: 'arm64' }
    if (result.architecture === 'x86') return { ...visitor, arch: 'amd64' }
  } catch {
    // Browsers may deny high-entropy hints even when the API exists.
  } finally {
    clearTimeout(timer)
  }
  return visitor
}

export function createDownloadVisitor(visitor = detectVisitorEnvironment(), hints = browserHints()) {
  if (visitor.platform !== 'macos' || visitor.arch !== undefined
    || !hints?.getHighEntropyValues || (hints.platform !== undefined && hints.platform !== 'macOS')) {
    return { visitor }
  }
  // Tab focus may prefetch the manifest, but only a visit to Mac downloads needs CPU hints.
  let pending: Promise<VisitorEnvironment> | undefined
  return { visitor, resolve: () => pending ??= resolveMacChip(visitor, hints) }
}

function readNavigatorEnvironment(): VisitorEnvironmentInput {
  if (typeof navigator === 'undefined') return {}
  const userAgentDataPlatform = browserHints()?.platform
  return {
    userAgent: navigator.userAgent,
    platform: navigator.platform,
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
