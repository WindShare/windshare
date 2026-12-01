import { useSyncExternalStore } from 'react'
import {
  isOfficialDownloadsEnabled,
  parseReleaseDownloadsPayload,
  type ReleaseDownloadsManifest,
} from './release-downloads'

export const OFFICIAL_DOWNLOADS_MANIFEST_PATH = '/downloads/manifest.json'
const MANIFEST_FETCH_TIMEOUT_MS = 8_000

export type OfficialDownloadsState =
  | { readonly status: 'disabled' }
  | { readonly status: 'idle' }
  | { readonly status: 'loading' }
  | { readonly status: 'ready'; readonly manifest: ReleaseDownloadsManifest }
  | { readonly status: 'unavailable' }

export interface OfficialDownloadsStore {
  readonly getSnapshot: () => OfficialDownloadsState
  readonly subscribe: (listener: () => void) => () => void
  readonly ensureLoaded: () => Promise<void>
}

export interface OfficialDownloadsStoreOptions {
  readonly enabled: boolean
  readonly fetchImpl?: typeof fetch
  readonly timeoutMs?: number
  readonly onUnavailable?: (reason: string) => void
}

const DISABLED_STATE: OfficialDownloadsState = { status: 'disabled' }
const IDLE_STATE: OfficialDownloadsState = { status: 'idle' }
const LOADING_STATE: OfficialDownloadsState = { status: 'loading' }
const UNAVAILABLE_STATE: OfficialDownloadsState = { status: 'unavailable' }

function defaultUnavailableLogger(reason: string): void {
  console.warn({ event: 'official_downloads_manifest_unavailable', path: OFFICIAL_DOWNLOADS_MANIFEST_PATH, reason })
}

function resolveResponseManifest(
  response: Response,
  rawPayload: unknown,
): { readonly manifest: ReleaseDownloadsManifest } | { readonly reason: string } {
  if (!response.ok) return { reason: `http_${response.status}` }
  const contentType = (response.headers.get('content-type') ?? '').toLowerCase()
  // Reject SPA HTML fallback so missing or misrouted manifests never surface broken links.
  if (contentType.includes('text/html')) return { reason: 'html_fallback' }
  const manifest = parseReleaseDownloadsPayload(rawPayload)
  if (manifest === undefined) return { reason: 'invalid_manifest' }
  return { manifest }
}

async function fetchManifestPayload(
  fetchImpl: typeof fetch,
  timeoutMs: number,
): Promise<{ readonly manifest: ReleaseDownloadsManifest } | { readonly reason: string }> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  try {
    const response = await fetchImpl(OFFICIAL_DOWNLOADS_MANIFEST_PATH, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      signal: controller.signal,
    })
    if (!response.ok) return { reason: `http_${response.status}` }
    const contentType = (response.headers.get('content-type') ?? '').toLowerCase()
    if (contentType.includes('text/html')) return { reason: 'html_fallback' }
    let payload: unknown
    try {
      payload = await response.json()
    } catch {
      return { reason: 'invalid_json' }
    }
    return resolveResponseManifest(response, payload)
  } catch (error) {
    if (controller.signal.aborted) return { reason: 'timeout' }
    return { reason: error instanceof Error ? error.name : 'network_error' }
  } finally {
    clearTimeout(timer)
  }
}

export function createOfficialDownloadsStore(
  options: OfficialDownloadsStoreOptions,
): OfficialDownloadsStore {
  let state: OfficialDownloadsState = options.enabled ? IDLE_STATE : DISABLED_STATE
  let pending: Promise<void> | undefined
  const listeners = new Set<() => void>()
  const fetchImpl = options.fetchImpl ?? ((...args: Parameters<typeof fetch>) => fetch(...args))
  const timeoutMs = options.timeoutMs ?? MANIFEST_FETCH_TIMEOUT_MS
  const onUnavailable = options.onUnavailable ?? defaultUnavailableLogger

  const emit = (next: OfficialDownloadsState) => {
    state = next
    for (const listener of listeners) listener()
  }

  const ensureLoaded = (): Promise<void> => {
    if (state.status !== 'idle') return pending ?? Promise.resolve()
    emit(LOADING_STATE)
    const request = fetchManifestPayload(fetchImpl, timeoutMs).then(result => {
      pending = undefined
      if ('manifest' in result) {
        emit({ status: 'ready', manifest: result.manifest })
        return
      }
      onUnavailable(result.reason)
      emit(UNAVAILABLE_STATE)
    })
    pending = request
    return request
  }

  return {
    getSnapshot: () => state,
    subscribe: listener => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    ensureLoaded,
  }
}

const officialDownloadsStore = createOfficialDownloadsStore({
  enabled: isOfficialDownloadsEnabled(),
})

export function prefetchOfficialDownloads(): void {
  void officialDownloadsStore.ensureLoaded()
}

export function useOfficialDownloadsState(): OfficialDownloadsState {
  return useSyncExternalStore(
    officialDownloadsStore.subscribe,
    officialDownloadsStore.getSnapshot,
    officialDownloadsStore.getSnapshot,
  )
}
