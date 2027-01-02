import { randomBytes } from 'node:crypto'
import { expect, test } from '@playwright/test'
import { connection } from '../src/ui/locales/en/connection'
import { openApplication, reloadApplication } from '../test/browser/application/navigation'
import { withCapabilityRedaction } from './fixtures/capability-redactor'
import { capabilityUrl, DirectProductStack, type DirectPickupShare } from './fixtures/direct-product-stack'
import { interruptFirstJoin, observeTraffic } from './fixtures/pickup/browser'
import { download, FILE_NAME, requireCleanAddress, requireFreshEntry, submit } from './fixtures/pickup/visit'
import { installPortableRelayCapabilities } from './fixtures/portable-relay-capabilities'

const FILE_BYTES = 4096

async function waitForSender(
  stack: DirectProductStack, share: DirectPickupShare, reason: 'confirmed' | 'resumed', count = 1,
) {
  await expect.poll(async () => {
    const events = await stack.senderTraceRecords(share)
    return events.filter(record => {
      const entry = record as { event?: string, payload?: { reason?: string } }
      return entry.event === 'share_pairing' && entry.payload?.reason === reason
    }).length
  }, { message: 'Pickup sender should report ' + reason }).toBe(count)
}

test('ordinary home and link downloads skip pairing', async ({ page }) => {
  const stack = new DirectProductStack('link-without-pickup')
  await stack.start()
  try {
    const bytes = randomBytes(FILE_BYTES)
    const share = await stack.share(await stack.createFile(FILE_NAME, bytes))
    const traffic = observeTraffic(page, stack.pickupRoutes)
    await installPortableRelayCapabilities(page)
    await openApplication(page, stack.baseURL)
    await page.getByRole('textbox').waitFor()
    const url = capabilityUrl(share)
    await withCapabilityRedaction(() => openApplication(page, url), {
      completeUrl: url, fragment: new URL(url).hash, separateKey: share.key,
    })
    await download(page, bytes)
    // Browser events alone would miss a CLI that eagerly discovers or registers.
    expect(stack.pickup.requests).toBe(0)
    expect(traffic).toMatchObject({ discoveries: 0, pickups: 0, pairingWorkers: 0, unexpected: 0 })
  } finally {
    await stack.dispose()
  }
})

test('one pickup survives a failed first JOIN and refuses a second tab', async ({ page, context }) => {
  const stack = new DirectProductStack('single-pickup')
  await stack.start()
  try {
    const bytes = randomBytes(FILE_BYTES)
    const share = await stack.share(await stack.createFile(FILE_NAME, bytes), { pickup: 'single', senderTrace: true })
    const traffic = observeTraffic(page, stack.pickupRoutes)
    await installPortableRelayCapabilities(page)
    await interruptFirstJoin(page)
    await openApplication(page, stack.baseURL)
    await submit(page, share)
    await download(page, bytes)
    await waitForSender(stack, share, 'confirmed')
    expect(await page.evaluate(() => performance.getEntriesByName('test:interrupted-join').length)).toBe(1)
    expect(traffic).toMatchObject({ pickups: 1, discoveries: 1, pairingWorkers: 1, unexpected: 0 })
    expect(traffic.relayConnections).toBeGreaterThan(1)
    requireCleanAddress(page, stack.baseURL + '/')

    const other = await context.newPage()
    const replay = observeTraffic(other, stack.pickupRoutes)
    await openApplication(other, stack.baseURL)
    await submit(other, share)
    await expect.poll(() => replay.refusals).toBe(1)
    expect(replay).toMatchObject({ relayConnections: 0, unexpected: 0 })
  } finally {
    await stack.dispose()
  }
})

test('a bookmarked pickup can end access and reuse the same code after sender recovery', async ({ page }) => {
  const stack = new DirectProductStack('reusable-pickup')
  await stack.start()
  try {
    const bytes = randomBytes(FILE_BYTES)
    const share = await stack.share(await stack.createFile(FILE_NAME, bytes), { pickup: 'reusable', senderTrace: true })
    if (share.pickupPage !== stack.baseURL + '/p') throw new Error('CLI published an unexpected pickup address')
    const traffic = observeTraffic(page, stack.pickupRoutes)
    await installPortableRelayCapabilities(page)
    await openApplication(page, share.pickupPage)
    await submit(page, share)
    await download(page, bytes)
    await waitForSender(stack, share, 'confirmed')
    requireCleanAddress(page, share.pickupPage)
    const connections = traffic.relayConnections
    await page.getByRole('button', { name: connection.endAccess }).click()
    await requireFreshEntry(page, share)
    await openApplication(page, stack.baseURL)
    await page.goBack()
    await requireFreshEntry(page, share)
    stack.pickup.interruptSender()
    await waitForSender(stack, share, 'resumed')
    await reloadApplication(page)
    await requireFreshEntry(page, share)
    expect(traffic).toMatchObject({ pickups: 1, relayConnections: connections })
    await submit(page, share)
    await download(page, bytes)
    await waitForSender(stack, share, 'confirmed', 2)
    await reloadApplication(page)
    await requireFreshEntry(page, share)
    expect(traffic).toMatchObject({ pickups: 2, unexpected: 0 })
  } finally {
    await stack.dispose()
  }
})
