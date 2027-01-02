import { readFile } from 'node:fs/promises'
import { expect, type Page } from '@playwright/test'
import { saving } from '../../../src/ui/locales/en/saving'
import { withCapabilityRedaction } from '../capability-redactor'
import type { Pickup } from './sender'

export const FILE_NAME = 'pickup.bin'
const DOWNLOAD_TIMEOUT_MS = 20_000

// A regression could put the credential into the URL. Never echo it in a failure.
export function requireCleanAddress(page: Page, expected: string) {
  if (page.url() !== expected) throw new Error('Pickup changed the public entry URL')
}

export async function requireFreshEntry(page: Page, share: Pickup) {
  const input = page.getByRole('textbox')
  await input.waitFor()
  requireCleanAddress(page, share.pickupPage)
  if (await input.inputValue()) throw new Error('The previous visit left a credential in the entry form')
}

export async function submit(page: Page, share: Pickup) {
  const input = page.getByRole('textbox')
  await withCapabilityRedaction(async () => {
    await input.fill(share.code.display())
    await input.press('Enter')
  }, { separateKey: share.code.display(), fragment: share.code.digits() })
}

export async function download(page: Page, expected: Buffer) {
  const [file] = await Promise.all([
    page.waitForEvent('download', { timeout: DOWNLOAD_TIMEOUT_MS }),
    page.getByRole('button', { name: saving.downloadFile, exact: true }).click(),
  ])
  expect(file.suggestedFilename()).toBe(FILE_NAME)
  expect((await readFile(await file.path())).equals(expected)).toBe(true)
}
