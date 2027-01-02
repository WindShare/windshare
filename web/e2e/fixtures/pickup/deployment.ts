import { randomBytes } from 'node:crypto'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { DirectProcess } from '../direct-process'
import { startNativeRelay } from '../native-relay'
import type { PickupNetwork } from '../../../src/network/contracts/pickup-route'
import type { PickupRoutes } from './browser'
import { DISCOVERY_PATH } from './native-proxy'
import { evidence, readPickup, type Pickup } from './sender'
import { shardProbe } from './shard'
import { FILE_NAME } from './visit'

const FILE_BYTES = 128 * 1024
type Probe = ReturnType<typeof shardProbe>
export type Deployment = PickupRoutes & {
  readonly wind: string
  readonly config: string
  readonly primary: string
} & (
  | { kind: 'self-hosted', probe: Probe | undefined }
  | { kind: 'official', backup: string, clientAsset: string, probe: Probe, close: () => Promise<void> }
)

export async function pickupDeployment(directory: string): Promise<Deployment> {
  const {
    WINDSHARE_PICKUP_CLI: wind, WINDSHARE_CONFIG_FILE: config,
    WINDSHARE_PICKUP_ENDPOINT: endpoint, WINDSHARE_PICKUP_PROBE_FILE: probe,
    WINDSHARE_PICKUP_RELEASE: release, WINDSHARE_PICKUP_NATIVE: native,
    WINDSHARE_PICKUP_CLIENT: clientAsset,
  } = process.env
  if (!wind || !config) throw new Error('Run the isolated pickup smoke')
  if (endpoint && !release) {
    return {
      kind: 'self-hosted', wind, config, primary: endpoint, relay: endpoint,
      discovery: endpoint + DISCOVERY_PATH, pairing: endpoint + '/v2/pairing',
      probe: probe ? shardProbe(endpoint, probe) : undefined,
    }
  }
  if (!release || !probe || !native || !clientAsset || endpoint) throw new Error('Missing isolated pickup deployment')
  const { link_host: primary, backup_entry: backup, pairing_url: pairing } =
    JSON.parse(await readFile(release, 'utf8')) as PickupNetwork
  if (!pairing || new Set([primary, backup, pairing].map(url => new URL(url).origin)).size !== 3) {
    throw new Error('Expected separate primary, backup and pairing origins')
  }
  const control = shardProbe(new URL(pairing).origin, probe)
  const { relay, origin } = await startNativeRelay(native, join(directory, 'relay'), [primary, backup], 'pickup-relay')
  return {
    kind: 'official', wind, config, primary, backup, clientAsset, relay: origin, pairing,
    probe: control, close: () => relay.stop(),
  }
}

interface Publication {
  readonly bytes: Buffer
  readonly trace: string
  readonly started: number
}

export type Offer = Publication & Pickup

export async function withSender(
  deployment: Deployment,
  mode: 'single' | 'reusable' | 'link', exercise: (sender: DirectProcess, file: Publication) => Promise<void>,
) {
  const { wind, config } = deployment
  const directory = await mkdtemp(join(tmpdir(), 'windshare-pickup-'))
  const trace = join(directory, 'sender.ndjson')
  const file = join(directory, FILE_NAME)
  const bytes = randomBytes(FILE_BYTES)
  try {
    await writeFile(file, bytes)
    // Only the file transport is explicit. The built-in release or saved
    // frontend must independently select the correct pickup service.
    const args = ['share', file, '--relay', deployment.relay, '--trace', trace]
    if (mode !== 'link') args.push(mode === 'single' ? '--code' : '--reusable-code')
    const anonymous = mode === 'single' && deployment.kind === 'official'
    const profile = anonymous ? join(directory, 'anonymous.json') : config
    if (anonymous) await writeFile(profile, '{"profiles":[]}', { mode: 0o600 })
    const started = performance.now()
    const sender = new DirectProcess(wind, args, {
      cwd: directory, operationId: 'cloudflare-pickup-' + mode,
      environment: { ...process.env, WINDSHARE_CONFIG_FILE: profile },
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

export async function withOffer(
  deployment: Deployment, mode: 'single' | 'reusable', exercise: (offer: Offer) => Promise<void>,
) {
  await withSender(deployment, mode, async (sender, file) => {
    const pickup = await readPickup(sender).finally(() => sender.consumeReadiness())
    if (pickup.pickupPage !== deployment.primary + '/p') throw new Error('Unexpected deployment pickup address')
    await exercise({ ...pickup, ...file })
    console.info(JSON.stringify({ event: 'cloudflare_pickup_passed', mode, bytes: file.bytes.length, ...await evidence(file.trace) }))
  })
}
