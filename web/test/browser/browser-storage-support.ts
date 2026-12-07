import { rm } from 'node:fs/promises'

import { test, type Page } from '@playwright/test'

interface OriginPrivateStorageManager extends StorageManager {
  getDirectory(): Promise<FileSystemDirectoryHandle>
}

const PROFILE_REMOVAL_MAX_RETRIES = 5
const PROFILE_REMOVAL_RETRY_DELAY_MS = 100

export async function requireOriginPrivateStorage(
  page: Page,
  browserName: string,
): Promise<void> {
  const available = await page.evaluate(async () => {
    const storage = navigator.storage as Partial<OriginPrivateStorageManager> | undefined
    if (typeof storage?.getDirectory !== 'function') return false
    // WebKit 27.2+ and Safari Private Browsing expose StorageManager.prototype.getDirectory
    // in ephemeral contexts, yet reject calls with UnknownError; probe runtime usability.
    try {
      const root = await storage.getDirectory()
      return root !== null && typeof root === 'object'
    } catch {
      return false
    }
  })
  // Recovery needs real OPFS; portable output is matrix-tested when this environment lacks it.
  test.skip(!available, `Current ${browserName} test environment cannot open Origin Private File System via navigator.storage.getDirectory()`)
}

export async function removePersistentBrowserProfile(profile: string): Promise<void> {
  // Browser processes can release profile handles shortly after context.close resolves on Windows.
  await rm(profile, {
    recursive: true,
    force: true,
    maxRetries: PROFILE_REMOVAL_MAX_RETRIES,
    retryDelay: PROFILE_REMOVAL_RETRY_DELAY_MS,
  })
}
