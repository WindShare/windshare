import { useSyncExternalStore } from 'react'
import {
  isOfficialDownloadsEnabled,
  parseReleaseDownloadsPayload,
  type ReleaseDownloadsManifest,
} from './release-downloads'

export const OFFICIAL_DOWNLOADS_MANIFEST_PATH = '/downloads/manifest.json'
const MANIFEST_FETCH_TIMEOUT_MS = 8_000
const DEFAULT_MAX_TRANSIENT_RETRIES = 2
const HTTP_REQUEST_TIMEOUT = 408
const HTTP_TOO_MANY_REQUESTS = 429
const HTTP_SERVER_ERROR_MIN = 500

export type OfficialDownloadsState =
  | { readonly status: 'disabled' }
  | { readonly status: 'idle' }
  | { readonly status: 'loading' }
  | { readonly status: 'ready'; readonly manifest: ReleaseDownloadsManifest }
  | { readonly status: 'unavailable' }

export type OfficialDownloadsTrigger = 'prefetch' | 'load'

export interface OfficialDownloadsFailureDetail {
  readonly reason: string
  readonly transient: boolean
  readonly trigger: OfficialDownloadsTrigger
  readonly retryable: boolean
}

export interface OfficialDownloadsStore {
  readonly getSnapshot: () => OfficialDownloadsState
  readonly subscribe: (listener: () => void) => () => void
  readonly prefetch: () => Promise<void>
  readonly load: () => Promise<void>
}

export interface OfficialDownloadsStoreOptions {
  readonly enabled: boolean
  readonly fetchImpl?: typeof fetch
  readonly timeoutMs?: number
  readonly maxTransientRetries?: number
  readonly onUnavailable?: (reason: string, detail: OfficialDownloadsFailureDetail) => void
}

type ManifestFetchFailure = {
  readonly ok: false
  readonly reason: string
  readonly transient: boolean
}

type ManifestFetchResult =
  | { readonly ok: true; readonly manifest: ReleaseDownloadsManifest }
  | ManifestFetchFailure

type StorePhase =
  | { readonly kind: 'disabled' }
  | { readonly kind: 'idle' }
  | { readonly kind: 'loading'; readonly pending: Promise<void> }
  | { readonly kind: 'ready' }
  | { readonly kind: 'transient_unavailable'; readonly transientRetriesUsed: number }
  | { readonly kind: 'permanent_unavailable' }

const DISABLED_STATE: OfficialDownloadsState = { status: 'disabled' }
const IDLE_STATE: OfficialDownloadsState = { status: 'idle' }
const LOADING_STATE: OfficialDownloadsState = { status: 'loading' }
const UNAVAILABLE_STATE: OfficialDownloadsState = { status: 'unavailable' }

function defaultUnavailableLogger(reason: string, detail: OfficialDownloadsFailureDetail): void {
  console.warn({
    event: 'official_downloads_manifest_unavailable',
    path: OFFICIAL_DOWNLOADS_MANIFEST_PATH,
    reason,
    transient: detail.transient,
    trigger: detail.trigger,
    retryable: detail.retryable,
  })
}

function isTransientHttpStatus(status: number): boolean {
  return status === HTTP_REQUEST_TIMEOUT
    || status === HTTP_TOO_MANY_REQUESTS
    || status >= HTTP_SERVER_ERROR_MIN
}

function isSyntaxError(error: unknown): boolean {
  return error instanceof SyntaxError || (error instanceof Error && error.name === 'SyntaxError')
}

async function readJsonPayload(
  response: Response,
  signal: AbortSignal,
): Promise<{ readonly ok: true; readonly payload: unknown } | ManifestFetchFailure> {
  try {
    return { ok: true, payload: await response.json() }
  } catch (error) {
    // Aborting the fetch signal interrupts body reads with AbortError; classify
    // that as a transient timeout rather than swallowing it as malformed JSON.
    if (signal.aborted) return { ok: false, reason: 'timeout', transient: true }
    if (isSyntaxError(error)) return { ok: false, reason: 'invalid_json', transient: false }
    throw error
  }
}

async function fetchManifestPayload(
  fetchImpl: typeof fetch,
  timeoutMs: number,
): Promise<ManifestFetchResult> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  try {
    const response = await fetchImpl(OFFICIAL_DOWNLOADS_MANIFEST_PATH, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      signal: controller.signal,
    })
    if (!response.ok) {
      return {
        ok: false,
        reason: `http_${response.status}`,
        transient: isTransientHttpStatus(response.status),
      }
    }
    const contentType = (response.headers.get('content-type') ?? '').toLowerCase()
    // Reject SPA HTML fallback so missing or misrouted manifests never surface broken links.
    if (contentType.includes('text/html')) {
      return { ok: false, reason: 'html_fallback', transient: false }
    }
    const body = await readJsonPayload(response, controller.signal)
    if (!body.ok) return body
    const manifest = parseReleaseDownloadsPayload(body.payload)
    if (manifest === undefined) {
      return { ok: false, reason: 'invalid_manifest', transient: false }
    }
    return { ok: true, manifest }
  } catch (error) {
    if (controller.signal.aborted) return { ok: false, reason: 'timeout', transient: true }
    return {
      ok: false,
      reason: error instanceof Error ? error.name : 'network_error',
      transient: true,
    }
  } finally {
    clearTimeout(timer)
  }
}

export function createOfficialDownloadsStore(
  options: OfficialDownloadsStoreOptions,
): OfficialDownloadsStore {
  let phase: StorePhase = options.enabled ? { kind: 'idle' } : { kind: 'disabled' }
  let snapshot: OfficialDownloadsState = options.enabled ? IDLE_STATE : DISABLED_STATE
  const listeners = new Set<() => void>()
  const fetchImpl = options.fetchImpl ?? ((...args: Parameters<typeof fetch>) => fetch(...args))
  const timeoutMs = options.timeoutMs ?? MANIFEST_FETCH_TIMEOUT_MS
  const maxTransientRetries = Math.max(0, Math.floor(options.maxTransientRetries ?? DEFAULT_MAX_TRANSIENT_RETRIES))
  const onUnavailable = options.onUnavailable ?? defaultUnavailableLogger

  const transition = (nextPhase: StorePhase, nextSnapshot: OfficialDownloadsState) => {
    phase = nextPhase
    snapshot = nextSnapshot
    for (const listener of listeners) listener()
  }

  const startRequest = (trigger: OfficialDownloadsTrigger): Promise<void> => {
    if (phase.kind === 'loading') return phase.pending
    let transientRetriesUsed: number
    if (phase.kind === 'idle') {
      transientRetriesUsed = 0
    } else if (
      // Only explicit tab activation may retry transient failures; speculative
      // hover/focus stays silent after a failure to avoid request spam and layout shift.
      trigger === 'load'
      && phase.kind === 'transient_unavailable'
      && phase.transientRetriesUsed < maxTransientRetries
    ) {
      transientRetriesUsed = phase.transientRetriesUsed + 1
    } else {
      return Promise.resolve()
    }

    let resolvePending!: () => void
    const pending = new Promise<void>(resolve => {
      resolvePending = resolve
    })
    transition({ kind: 'loading', pending }, LOADING_STATE)

    void fetchManifestPayload(fetchImpl, timeoutMs).then(result => {
      try {
        if (result.ok) {
          transition({ kind: 'ready' }, { status: 'ready', manifest: result.manifest })
          return
        }
        const retryable = result.transient && transientRetriesUsed < maxTransientRetries
        transition(
          retryable
            ? { kind: 'transient_unavailable', transientRetriesUsed }
            : { kind: 'permanent_unavailable' },
          UNAVAILABLE_STATE,
        )
        onUnavailable(result.reason, {
          reason: result.reason,
          transient: result.transient,
          trigger,
          retryable,
        })
      } finally {
        resolvePending()
      }
    })
    return pending
  }

  return {
    getSnapshot: () => snapshot,
    subscribe: listener => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    prefetch: () => startRequest('prefetch'),
    load: () => startRequest('load'),
  }
}

const officialDownloadsStore = createOfficialDownloadsStore({
  enabled: isOfficialDownloadsEnabled(),
})

export function prefetchOfficialDownloads(): void {
  void officialDownloadsStore.prefetch()
}

export function loadOfficialDownloads(): void {
  void officialDownloadsStore.load()
}

export function useOfficialDownloadsState(): OfficialDownloadsState {
  return useSyncExternalStore(
    officialDownloadsStore.subscribe,
    officialDownloadsStore.getSnapshot,
    officialDownloadsStore.getSnapshot,
  )
}
