import { TRACE_QUERY_PARAMETER } from './intake'

export const PENDING_JOIN_STORAGE_KEY = 'windshare.pending-join.v1'
export const PENDING_JOIN_TTL_MILLISECONDS = 15 * 60 * 1_000
const CLOCK_SKEW_TOLERANCE_MILLISECONDS = 60 * 1_000

export type PendingJoinStoragePort = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>

export interface PendingJoinStore {
  save(pageUrl: string, capabilityInput: string): void
  restore(pageUrl: string): string | null
  clear(): void
}

interface StoredPendingJoin {
  readonly pageUrl: string
  readonly capabilityInput: string
  readonly storedAt: number
}

/**
 * Strip ephemeral query and fragment tokens so reload matching compares only the
 * sanitized route identity left in the browser location bar.
 */
export function normalizePendingJoinPageUrl(pageUrl: string): string | null {
  try {
    const normalized = new URL(pageUrl)
    normalized.searchParams.delete(TRACE_QUERY_PARAMETER)
    normalized.hash = ''
    return normalized.href
  } catch {
    return null
  }
}

function readStorage(resolve: () => PendingJoinStoragePort | null | undefined): PendingJoinStoragePort | null {
  try {
    return resolve() ?? null
  } catch {
    // Restricted frames or storage-disabled profiles fall back to memory-only joins.
    return null
  }
}

function parseStoredPendingJoin(raw: string): StoredPendingJoin | null {
  try {
    const parsed: unknown = JSON.parse(raw)
    if (typeof parsed !== 'object' || parsed === null) return null
    const record = parsed as Record<string, unknown>
    if (
      typeof record.pageUrl !== 'string'
      || typeof record.capabilityInput !== 'string'
      || record.capabilityInput.length === 0
      || typeof record.storedAt !== 'number'
      || !Number.isFinite(record.storedAt)
    ) {
      return null
    }
    return {
      pageUrl: record.pageUrl,
      capabilityInput: record.capabilityInput,
      storedAt: record.storedAt,
    }
  } catch {
    return null
  }
}

function safeRemove(storage: PendingJoinStoragePort): void {
  try {
    storage.removeItem(PENDING_JOIN_STORAGE_KEY)
  } catch {
    // Storage failures cannot disrupt receiver lifecycle transitions.
  }
}

/**
 * Holds a tab-scoped capability ONLY while an initial join is still in flight so
 * browser refresh on poor networks resumes connecting instead of dropping the share.
 * Cleared immediately once the share joins, cancels, or fails terminally.
 */
export function createPendingJoinStore(
  resolveStorage: () => PendingJoinStoragePort | null | undefined,
  now: () => number = () => Date.now(),
): PendingJoinStore {
  return {
    save(pageUrl: string, capabilityInput: string): void {
      const normalizedPageUrl = normalizePendingJoinPageUrl(pageUrl)
      if (normalizedPageUrl === null || capabilityInput.length === 0) return
      const storage = readStorage(resolveStorage)
      if (storage === null) return
      const payload: StoredPendingJoin = {
        pageUrl: normalizedPageUrl,
        capabilityInput,
        storedAt: now(),
      }
      try {
        storage.setItem(PENDING_JOIN_STORAGE_KEY, JSON.stringify(payload))
      } catch {
        // Best-effort tab recovery must never prevent a live in-memory join.
      }
    },

    restore(pageUrl: string): string | null {
      const normalizedPageUrl = normalizePendingJoinPageUrl(pageUrl)
      const storage = readStorage(resolveStorage)
      if (storage === null) return null
      let raw: string | null
      try {
        raw = storage.getItem(PENDING_JOIN_STORAGE_KEY)
      } catch {
        return null
      }
      if (raw === null) return null
      const stored = parseStoredPendingJoin(raw)
      const currentTime = now()
      const expired = stored === null
        || normalizedPageUrl === null
        || stored.pageUrl !== normalizedPageUrl
        || currentTime - stored.storedAt > PENDING_JOIN_TTL_MILLISECONDS
        || stored.storedAt - currentTime > CLOCK_SKEW_TOLERANCE_MILLISECONDS
      if (expired) {
        safeRemove(storage)
        return null
      }
      return stored.capabilityInput
    },

    clear(): void {
      const storage = readStorage(resolveStorage)
      if (storage !== null) safeRemove(storage)
    },
  }
}
