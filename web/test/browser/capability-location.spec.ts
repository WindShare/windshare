import { expect, test } from '@playwright/test'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { openApplication, reloadApplication } from './application/navigation'

const EMPTY_SHARE_PATH = '/s/AAAAAAAAAAAAAAAA'
const INVALID_SHARE_LINK = `${EMPTY_SHARE_PATH}#invalid-key`
const WECHAT_USER_AGENT = 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48'

test('same-document share navigation reaches the receiver and consumes its fragment', async ({ page }) => {
  await openApplication(page, EMPTY_SHARE_PATH)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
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
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
    window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
  })
  expect(await openApplication(page, INVALID_SHARE_LINK)).toBeNull()
  await expect(page.locator('.share-workspace')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')
})

test('reloading while connecting resumes the share instead of dropping to the portal', async ({ page }) => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(7), new Uint8Array(16).fill(9))
  await openApplication(page, `/${key.shareId}#${key.encoded}`)
  await expect(page.locator('.connecting-card')).toBeVisible()
  await expect.poll(() => new URL(page.url()).hash).toBe('')

  await reloadApplication(page)
  await expect(page.locator('.connecting-card')).toBeVisible()
  await expect(page.locator('.portal-root')).toHaveCount(0)
  await expect.poll(() => new URL(page.url()).hash).toBe('')

  await page.getByRole('button', { name: /^(?:Cancel|取消)$/u }).click()
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
  await reloadApplication(page)
  await expect(page.locator('.share-recovery-surface')).toBeVisible()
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
})
