import { setTimeout as delay } from 'node:timers/promises'
import { expect, test, type Browser } from '@playwright/test'
import { openApplication } from '../test/browser/application/navigation'
import { withCapabilityRedaction } from './fixtures/capability-redactor'
import { interruptPickup, observeTraffic } from './fixtures/pickup/browser'
import { pickupDeployment, withOffer, withSender, type Deployment, type Offer } from './fixtures/pickup/deployment'
import { evidence, readSenderTrace } from './fixtures/pickup/sender'
import { download, requireCleanAddress, submit } from './fixtures/pickup/visit'
import { installPortableRelayCapabilities } from './fixtures/portable-relay-capabilities'

const PROGRESS_INTERVAL_MS = 60_000
let deployment: Deployment
test.beforeAll(async () => {
  deployment = await pickupDeployment(test.info().outputDir)
})
test.afterAll(async () => {
  if (deployment?.kind === 'official') await deployment.close()
})

function bookmark() {
  return (deployment.kind === 'official' ? deployment.backup : deployment.primary) + '/p'
}

async function checkLink(browser: Browser, pairing: 'available' | 'paused' | 'registration-failed') {
  const mode = pairing === 'registration-failed' ? 'single' : 'link'
  await withSender(deployment, mode, async (sender, file) => {
    const [, url] = await sender.waitFor('stdout', /^Link: (.+)\r?\n/mu).finally(() => sender.consumeReadiness())
    const publishedMs = Math.round(performance.now() - file.started)
    if (!url) throw new Error('Missing share link')
    const address = URL.parse(url)
    if (!address || address.origin !== deployment.primary) throw new Error('Unexpected link origin')
    if (mode === 'single') {
      // Exercise the same publication after a real registration rejection.
      await expect.poll(() => evidence(file.trace)).toMatchObject({ rejectedRegistrations: 1, retired: 1 })
    }
    const context = await browser.newContext({ locale: 'en-US' })
    try {
      const page = await context.newPage()
      await installPortableRelayCapabilities(page)
      const traffic = observeTraffic(page, deployment)
      await withCapabilityRedaction(async () => {
        await openApplication(page, url)
        await download(page, file.bytes)
      }, { completeUrl: url, fragment: address.hash })
      expect(traffic).toMatchObject({ discoveries: 0, pickups: 0, pairingWorkers: 0, clientLoads: 0, unexpected: 0 })
      expect(traffic.relayConnections).toBeGreaterThan(0)
      if (mode === 'link') expect((await readSenderTrace(file.trace)).includes('pairing_transport')).toBe(false)
      console.info(JSON.stringify({ event: 'cloudflare_link_passed', pairing, publishedMs, bytes: file.bytes.length }))
    } finally {
      await context.close()
    }
  })
}

type Outcome = 'refused' | { confirmed: number, afterGrant?: () => Promise<void> }

async function visit(browser: Browser, offer: Offer, address: string, outcome: Outcome) {
  const context = await browser.newContext({ locale: 'en-US' })
  try {
    const page = await context.newPage()
    // Both authorization and the checked file bytes must traverse the deployment.
    await installPortableRelayCapabilities(page)
    const traffic = observeTraffic(page, deployment)
    await openApplication(page, address)
    expect(traffic).toMatchObject({
      discoveries: 0, pickups: 0, clientLoads: 0, pairingWorkers: 0, relayConnections: 0, unexpected: 0,
    })
    await submit(page, offer)
    if (outcome === 'refused') {
      await expect.poll(() => traffic.refusals).toBe(1)
      expect(traffic.relayConnections).toBe(0)
    } else {
      await expect.poll(async () => (await evidence(offer.trace)).confirmed).toBe(outcome.confirmed)
      await outcome.afterGrant?.()
      await download(page, offer.bytes)
      expect(traffic.relayConnections).toBeGreaterThan(0)
    }
    requireCleanAddress(page, address)
    expect(traffic).toMatchObject({ pickups: 1, pairingWorkers: 1, discoveries: deployment.discovery ? 1 : 0, unexpected: 0 })
    if (deployment.kind === 'official') expect(traffic.clientLoads).toBe(1)
    const entry = address === offer.pickupPage ? 'bookmark' : 'backup'
    console.info(JSON.stringify({
      event: 'pickup_visit', entry: address === deployment.primary + '/' ? 'home' : entry,
      result: outcome === 'refused' ? 'refused' : 'downloaded', ...traffic,
    }))
  } finally {
    await context.close()
  }
}

test('deployed home issues one grant and rejects a new browser at /p', async ({ browser }) => {
  await withOffer(deployment, 'single', async offer => {
    await visit(browser, offer, deployment.primary + '/', { confirmed: 1 })
    await visit(browser, offer, bookmark(), 'refused')
    expect((await evidence(offer.trace)).confirmed).toBe(1)
  })
  if (deployment.kind === 'official') {
    await withOffer(deployment, 'single', offer => visit(browser, offer, bookmark(), { confirmed: 1 }))
  }
})

async function waitBeyondLease(trace: string, minimumMs: number) {
  await expect.poll(async () => (await evidence(trace)).ttlMs).toBeGreaterThan(0)
  const { ttlMs } = await evidence(trace)
  const holdMs = Math.max(ttlMs, minimumMs)
  const started = performance.now()
  console.info(JSON.stringify({ event: 'cloudflare_pickup_wait', holdMs }))
  // Observe only the local trace. Polling the Worker would keep the shard awake.
  for (;;) {
    await delay(Math.min(PROGRESS_INTERVAL_MS, holdMs - (performance.now() - started)))
    const idle = await evidence(trace)
    const elapsedMs = performance.now() - started
    console.info(JSON.stringify({ event: 'cloudflare_pickup_idle_progress', elapsedMs: Math.round(elapsedMs), ...idle }))
    expect(idle.retired).toBe(0)
    if (elapsedMs >= holdMs) {
      expect(idle.renewals).toBeGreaterThan(0)
      return idle
    }
  }
}

async function abandonPickup(browser: Browser, offer: Offer) {
  const context = await browser.newContext()
  try {
    const page = await context.newPage()
    await interruptPickup(page, deployment)
    await openApplication(page, offer.pickupPage)
    await submit(page, offer)
    await expect.poll(() => evidence(offer.trace)).toMatchObject({ failures: 1, confirmed: 0 })
  } finally {
    await context.close()
  }
}

test('a renewed code opens the deployed bookmark on two independent devices', async ({ browser }, info) => {
  const { probe } = deployment
  if (probe) await checkLink(browser, 'available')
  await withOffer(deployment, 'reusable', async offer => {
    if (probe) await abandonPickup(browser, offer)
    const start = await probe?.status()
    const idle = await waitBeyondLease(offer.trace, Number(info.config.metadata.hold))
    if (probe && start) {
      await probe.interrupt(start)
      await expect.poll(async () => (await evidence(offer.trace)).resumed).toBeGreaterThan(idle.resumed)
      expect(await evidence(offer.trace)).toMatchObject({ failures: 1, confirmed: 0 })
    }
    await visit(browser, offer, bookmark(), { confirmed: 1 })
    await visit(browser, offer, offer.pickupPage, {
      confirmed: 2,
      async afterGrant() {
        if (!probe) return
        const before = await evidence(offer.trace)
        await probe.pause()
        await expect.poll(async () => (await evidence(offer.trace)).rejectedResumes).toBeGreaterThan(before.rejectedResumes)
      },
    })
    if (probe) expect((await evidence(offer.trace)).failures).toBe(1)
  })
  if (probe) {
    await checkLink(browser, 'paused')
    await checkLink(browser, 'registration-failed')
  }
})
