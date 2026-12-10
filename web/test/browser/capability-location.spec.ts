import { expect, test } from '@playwright/test'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { openApplication, reloadApplication } from './application/navigation'

const EMPTY_SHARE_PATH = '/s/AAAAAAAAAAAAAAAA'
const INVALID_SHARE_LINK = `${EMPTY_SHARE_PATH}#invalid-key`
const WECHAT_USER_AGENT = 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48'

test('same-document share navigation reaches the receiver and consumes its fragment', async ({ page }) => {
  await openApplication(page, EMPTY_SHARE_PATH)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'missing-key')
  const documentTimeOrigin = await page.evaluate(() => {
    window.windshareDiagnostics.enable()
    return performance.timeOrigin
  })

  // Invalid credentials exercise the shipped intake and join boundary without a network dependency.
  const response = await openApplication(page, INVALID_SHARE_LINK)
  expect(response).toBeNull()
  await expect(page.locator('.share-workspace')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')
  expect(await page.evaluate(() => performance.timeOrigin)).toBe(documentTimeOrigin)
  await expect.poll(() => page.evaluate(() => window.windshareDiagnostics.export()))
    .toContain('"event":"join_transition"')

  await reloadApplication(page)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  expect(await openApplication(page, INVALID_SHARE_LINK)).toBeNull()
  await expect(page.locator('.share-workspace')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')
})

test('portal anchors remain navigation anchors before and after reload', async ({ page }) => {
  await openApplication(page, '/')
  await expect(page.locator('.portal-root')).toBeVisible()
  await page.evaluate(() => window.windshareDiagnostics.enable())
  for (const fragment of ['features', 'how-it-works', 'cli', 'self-host']) {
    await page.locator(`.portal-nav a[href="#${fragment}"]`).click()
    await expect.poll(() => new URL(page.url()).hash).toBe(`#${fragment}`)
    await expect(page.locator('.portal-root')).toBeVisible()
  }
  await reloadApplication(page)
  await expect(page.locator('.portal-root')).toBeVisible()
  expect(new URL(page.url()).hash).toBe('#self-host')
  expect(await page.evaluate(() => window.windshareDiagnostics.export())).not.toContain('"event":"join_transition"')
})

test('a persisted page retains its location listener', async ({ page }) => {
  await openApplication(page, EMPTY_SHARE_PATH)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'missing-key')
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
    window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
  })
  expect(await openApplication(page, INVALID_SHARE_LINK)).toBeNull()
  await expect(page.locator('.share-workspace')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')
})

test('reloading while connecting keeps secrets out of storage, preserves stopped trace, and enters share recovery', async ({ page }) => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(7), new Uint8Array(16).fill(9))
  await openApplication(page, `/${key.shareId}?trace=1#${key.encoded}`)
  await expect(page.locator('.connecting-card')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')
  await expect.poll(() => new URL(page.url()).search).toBe('')

  const storedEntries = await page.evaluate(() => {
    const dump = (storage: Storage) => Array.from({ length: storage.length }, (_, index) => {
      const storageKey = storage.key(index)
      return storageKey === null ? '' : `${storageKey}=${storage.getItem(storageKey) ?? ''}`
    })
    return [...dump(window.sessionStorage), ...dump(window.localStorage)].join('\n')
  })
  expect(storedEntries).not.toContain(key.encoded)

  await page.evaluate(() => window.windshareDiagnostics.disable())
  await reloadApplication(page)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.connecting-card')).toHaveCount(0)
  expect(await page.evaluate(() => window.windshareDiagnostics.status().enabled)).toBe(false)
})

test('clicking the header logo while connecting from the portal returns home without looping', async ({ page }) => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(11), new Uint8Array(16).fill(13))
  await openApplication(page, '/')
  await expect(page.locator('.portal-root')).toBeVisible()

  const shareUrl = new URL(`/${key.shareId}#${key.encoded}`, page.url()).href
  await page.locator('#portal-share-key').fill(shareUrl)
  await page.locator('.portal-key-form button[type="submit"]').click()
  await expect(page.locator('.connecting-card')).toBeVisible()

  await page.locator('.app-shell-header a.brand').click()
  await expect(page.locator('.portal-root')).toBeVisible()
  await expect(page.locator('.connecting-card')).toHaveCount(0)
})

test('share recovery keeps invalid input inline and terminal join failure returns cleanly to recovery', async ({ page }) => {
  // A 16-character subpath with a trailing slash stays on the portal instead of entering recovery.
  await openApplication(page, '/windshare-portal/')
  await expect(page.locator('.portal-root')).toBeVisible()
  await expect(page.locator('.share-recovery-surface')).toHaveCount(0)

  await openApplication(page, EMPTY_SHARE_PATH)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'missing-key')

  const input = page.locator('#share-recovery-key')
  const truncatedUrl = new URL(`${EMPTY_SHARE_PATH}#truncated-key`, page.url()).href
  for (const invalidInput of [
    'typo-not-a-valid-key',
    truncatedUrl,
    'https://github.com/WindShare/windshare#readme',
  ]) {
    await input.fill(invalidInput)
    await page.locator('.share-recovery-submit').click()
    await expect(page.locator('.share-recovery-surface')).toBeVisible()
    await expect(input).toHaveValue(invalidInput)
    await expect(input).toHaveAttribute('aria-invalid', 'true')
    await expect(page.locator('#share-recovery-feedback')).toHaveAttribute('role', 'alert')
  }

  // Direct address-bar navigation with invalid credentials renders the centered failure card, not legacy .share-hero.
  expect(await openApplication(page, INVALID_SHARE_LINK)).toBeNull()
  await expect(page.locator('.initial-join-failure-card')).toBeVisible()
  await expect(page.locator('.initial-join-failure-card .focused-footer-link')).toBeVisible()
  await expect(page.locator('.share-hero')).toHaveCount(0)
  await expect(page.locator('.share-error')).toHaveCount(0)

  await page.locator('.initial-join-failure-card .primary-action').click()
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'enter-another')
  await expect(page.locator('.initial-join-failure-card')).toHaveCount(0)
})

test('cancelling initial connection on a share route distinguishes cancelled recovery from reload recovery', async ({ page }) => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(19), new Uint8Array(16).fill(21))
  await openApplication(page, `/${key.shareId}#${key.encoded}`)
  await expect(page.locator('.initial-join-encryption-pill')).toBeVisible()

  await page.locator('.connecting-card .focused-card-actions button').last().click()
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'cancelled')

  await reloadApplication(page)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.locator('.share-recovery-card')).toHaveAttribute('data-reason', 'missing-key')
})

test('portal join failure returns to the portal without a redundant back-home footer link', async ({ page }) => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(23), new Uint8Array(16).fill(29))
  await openApplication(page, '/')
  await expect(page.locator('.portal-root')).toBeVisible()

  // A syntactically valid Suite-02 link whose path share ID mismatches its key passes inline syntax
  // validation and triggers terminal invalid-link failure inside the receiver runtime.
  const mismatchedUrl = new URL(`/AAAAAAAAAAAAAAAA#${key.encoded}`, page.url()).href
  await page.locator('#portal-share-key').fill(mismatchedUrl)
  await page.locator('.portal-key-form button[type="submit"]').click()

  await expect(page.locator('.initial-join-failure-card')).toBeVisible()
  await expect(page.locator('.initial-join-failure-card .focused-footer-link')).toHaveCount(0)

  await page.locator('.initial-join-failure-card .primary-action').click()
  await expect(page.locator('.portal-root')).toBeVisible()
  await expect(page.locator('.initial-join-failure-card')).toHaveCount(0)
})

test('opening Downloads while the receiver runtime loads persists into receiver and does not reopen on return', async ({ page }) => {
  let releaseRuntime!: () => void
  const runtimeHeld = new Promise<void>(resolve => { releaseRuntime = resolve })
  await page.route('**/src/document/receiver-runtime.tsx*', async route => {
    await runtimeHeld
    await route.continue()
  })

  await openApplication(page, INVALID_SHARE_LINK)
  await expect(page.locator('.connecting-card')).toBeVisible()

  await page.locator('.downloads-entry').click()
  await expect(page.getByRole('dialog')).toBeVisible()

  releaseRuntime()
  await expect(page.locator('.downloads-sheet')).toBeVisible()

  await page.locator('.detail-sheet-return').click()
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(page.locator('.initial-join-failure-card')).toBeVisible()

  await page.locator('.initial-join-failure-card .primary-action').click()
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await expect(page.getByRole('dialog')).toHaveCount(0)
})

test.describe('in-app browser handoff lifecycle', () => {
  test.use({ userAgent: WECHAT_USER_AGENT })

  test('startup pageshow and unchanged bfcache restore do not duplicate handoff transitions', async ({ page }) => {
    await openApplication(page, INVALID_SHARE_LINK)
    await page.evaluate(() => new Promise<void>(resolve => { setTimeout(resolve, 0) }))
    expect(new URL(page.url()).hash).toBe('#invalid-key')
    expect(await page.evaluate(() => performance.getEntriesByName('windshare:startup:0:handoff').length)).toBe(1)

    await page.evaluate(() => {
      window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
      window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
    })
    expect(await page.evaluate(() => performance.getEntriesByName('windshare:startup:0:handoff').length)).toBe(1)
  })

  test('bare share route renders share recovery, preserves invalid input, and hands off valid keys', async ({ page }) => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(15), new Uint8Array(16).fill(17))
    await openApplication(page, `/${key.shareId}`)
    await expect(page.locator('.share-recovery-surface')).toBeVisible()
    await expect(page.locator('.portal-root')).toHaveCount(0)

    const input = page.locator('#share-recovery-key')
    const truncatedUrl = new URL(`/${key.shareId}#${key.encoded.slice(0, -2)}`, page.url()).href
    for (const invalidInput of ['invalid-wechat-key', truncatedUrl]) {
      await input.fill(invalidInput)
      await page.locator('.share-recovery-submit').click()
      await expect(input).toHaveValue(invalidInput)
      await expect(input).toHaveAttribute('aria-invalid', 'true')
      await expect(page.locator('#share-recovery-feedback')).toHaveAttribute('role', 'alert')
      await expect(page.locator('.open-browser-page')).toHaveCount(0)
    }

    await input.fill(key.encoded)
    await page.locator('.share-recovery-submit').click()
    await expect(page.locator('.open-browser-page')).toBeVisible()
    expect(new URL(page.url()).hash).toBe(`#${key.encoded}`)
  })
})
