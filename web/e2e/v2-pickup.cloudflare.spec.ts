import { randomBytes } from 'node:crypto'
import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { expect, test, type Browser } from '@playwright/test'
import { openApplication } from '../test/browser/application/navigation'
import { withCapabilityRedaction } from './fixtures/capability-redactor'
import { DirectProcess } from './fixtures/direct-process'
import { observeTraffic } from './fixtures/pickup/browser'
import { readPickup, readSenderTrace, type Pickup } from './fixtures/pickup/sender'
import { shardProbe } from './fixtures/pickup/shard'
import { download, FILE_NAME, requireCleanAddress, submit } from './fixtures/pickup/visit'
import { installPortableRelayCapabilities } from './fixtures/portable-relay-capabilities'

const FILE_BYTES = 128 * 1024
const PROGRESS_INTERVAL_MS = 60_000
const endpoint = process.env.WINDSHARE_PICKUP_ENDPOINT
const wind = process.env.WINDSHARE_PICKUP_CLI
const config = process.env.WINDSHARE_CONFIG_FILE
const probeFile = process.env.WINDSHARE_PICKUP_PROBE_FILE
const probe = endpoint && probeFile ? shardProbe(endpoint, probeFile) : undefined

interface SenderRecord {
  event: string
  payload: { operation?: string, result?: string, ttl_ms?: string, reason?: string }
}

async function evidence(trace: string) {
  const records = (await readSenderTrace(trace)).split('\n').filter(Boolean)
    .map(line => JSON.parse(line) as SenderRecord)
  const transport = records.filter(r => r.event === 'pairing_transport' && r.payload.result === 'ok')
  const count = (reason: string) => records.filter(r =>
    r.event === 'share_pairing' && r.payload.reason === reason).length
  return {
    ttlMs: Number(transport.find(r => r.payload.operation === 'activated')?.payload.ttl_ms),
    renewals: transport.filter(r => r.payload.operation === 'renew').length,
    resumed: count('resumed'),
    confirmed: count('confirmed'),
    retired: count('retired'),
    rejectedResumes: records.filter(r => r.event === 'pairing_transport' &&
      r.payload.operation === 'resume' && r.payload.result === 'busy').length,
  }
}

interface Publication {
  readonly bytes: Buffer
  readonly trace: string
  readonly started: number
}

type Offer = Publication & Pickup

async function withSender(
  mode: 'single' | 'reusable' | 'link', exercise: (sender: DirectProcess, file: Publication) => Promise<void>,
) {
  if (!endpoint || !wind || !config) throw new Error('Run the isolated Cloudflare deployment smoke')
  const directory = await mkdtemp(join(tmpdir(), 'windshare-pickup-'))
  const trace = join(directory, 'sender.ndjson')
  const file = join(directory, FILE_NAME)
  const bytes = randomBytes(FILE_BYTES)
  try {
    await writeFile(file, bytes)
    // Restrict transport to this Worker. Let the real imported frontend and
    // device profile determine pairing discovery and registration authority.
    const args = ['share', file, '--relay', endpoint, '--trace', trace]
    if (mode !== 'link') args.push(mode === 'single' ? '--code' : '--reusable-code')
    const started = performance.now()
    const sender = new DirectProcess(wind, args, {
      cwd: directory, operationId: 'cloudflare-pickup-' + mode,
      disclosure: { stdout: 'capability', stderr: 'private' },
    })
    try {
      await exercise(sender, { bytes, trace, started })
    } finally {
      await sender.stop()
    }
  } finally {
    await rm(directory, { recursive: true, force: true })
  }
}

async function withOffer(mode: 'single' | 'reusable', exercise: (offer: Offer) => Promise<void>) {
  await withSender(mode, async (sender, file) => {
    const pickup = await readPickup(sender).finally(() => sender.consumeReadiness())
    if (pickup.pickupPage !== endpoint + '/p') throw new Error('Unexpected deployment pickup address')
    await exercise({ ...pickup, ...file })
    console.info(JSON.stringify({ event: 'cloudflare_pickup_passed', mode, bytes: file.bytes.length, ...await evidence(file.trace) }))
  })
}

async function checkLink(browser: Browser, pairing: 'available' | 'paused') {
  await withSender('link', async (sender, file) => {
    const [, url] = await sender.waitFor('stdout', /^Link: (.+)\r?\n/mu).finally(() => sender.consumeReadiness())
    const publishedMs = Math.round(performance.now() - file.started)
    if (!url) throw new Error('Missing share link')
    const address = URL.parse(url)
    if (!address || address.origin !== endpoint) throw new Error('Unexpected link origin')
    const context = await browser.newContext({ locale: 'en-US' })
    try {
      const page = await context.newPage()
      await installPortableRelayCapabilities(page)
      const traffic = observeTraffic(page, address)
      await withCapabilityRedaction(async () => {
        await openApplication(page, url)
        await download(page, file.bytes)
      }, { completeUrl: url, fragment: address.hash })
      expect(traffic).toMatchObject({ discoveries: 0, pickups: 0, pairingWorkers: 0, offsite: 0 })
      expect(traffic.relayConnections).toBeGreaterThan(0)
      expect((await readSenderTrace(file.trace)).includes('pairing_transport')).toBe(false)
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
    const traffic = observeTraffic(page, new URL(address))
    await openApplication(page, address)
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
    expect(traffic.pickups).toBe(1)
    expect(traffic.offsite).toBe(0)
  } finally {
    await context.close()
  }
}

test('deployed home issues one grant and rejects a new browser at /p', async ({ browser }) => {
  await withOffer('single', async offer => {
    await visit(browser, offer, endpoint + '/', { confirmed: 1 })
    await visit(browser, offer, offer.pickupPage, 'refused')
    expect((await evidence(offer.trace)).confirmed).toBe(1)
  })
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

test('a renewed code opens the deployed bookmark on two independent devices', async ({ browser }, info) => {
  if (probe) await checkLink(browser, 'available')
  await withOffer('reusable', async offer => {
    const start = await probe?.status()
    const idle = await waitBeyondLease(offer.trace, Number(info.config.metadata.hold))
    if (probe && start) {
      await probe.interrupt(start)
      await expect.poll(async () => (await evidence(offer.trace)).resumed).toBeGreaterThan(idle.resumed)
    }
    await visit(browser, offer, offer.pickupPage, { confirmed: 1 })
    await visit(browser, offer, offer.pickupPage, {
      confirmed: 2,
      async afterGrant() {
        if (!probe) return
        const before = await evidence(offer.trace)
        await probe.pause()
        await expect.poll(async () => (await evidence(offer.trace)).rejectedResumes).toBeGreaterThan(before.rejectedResumes)
      },
    })
  })
  if (probe) await checkLink(browser, 'paused')
})
