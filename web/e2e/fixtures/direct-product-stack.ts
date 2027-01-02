import { Transform } from 'node:stream'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { connect, createServer, type Server, type Socket } from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { PairingCode } from '../../src/pairing/code'
import { RelayRequestProxy } from './relay-request-proxy'
import { NativePickupProxy } from './pickup/native-proxy'
import { DirectProcess } from './direct-process'
import { preparedDirectBinaryPaths, type DirectBinaryPaths } from './direct-product-binaries'
import {
  preparedProductFrontendDirectory,
  serveBuiltProductFrontend,
  startDevModuleFrontend,
  type ProductFrontend,
  type ProductFrontendMode,
} from './product-frontend'

const REPOSITORY_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../..')
const PROCESS_READINESS_TIMEOUT_MILLISECONDS = 20_000
const PROCESS_STOP_TIMEOUT_MILLISECONDS = 5_000
const RELAY_LISTENING_PATTERN = /^\{[^\r\n]*"event":"listening"[^\r\n]*\}$/mu
// A stdout chunk boundary is not a line boundary. Never accept a partial credential.
const BARE_LINK_PATTERN = /^Bare link: (.+)\r?\n/mu
const SEPARATE_KEY_PATTERN = /^Key: (.+)\r?\n/mu
const PICKUP_PATTERN = /^Pickup page: (.+)\r?\nPickup code: (.+)\r?\n/mu
export const DIRECT_TEST_BLOCK_BYTES = 64 * 1024

interface DirectRelayProfile {
  readonly url: string
  readonly access_key: string
}

export interface DirectShareOptions {
  readonly blockSizeBytes?: number
  readonly relayProfile?: DirectRelayProfile
  readonly turnServices?: readonly object[]
  readonly senderTrace?: boolean
}

export interface DirectStackTrace {
  readonly component: 'browser-direct-stack'
  readonly scenarioId: string
  readonly operationId: string
  readonly milestone: 'started' | 'ready' | 'stopped' | 'failed'
}

export interface DirectShare {
  readonly bareLink: string
  readonly key: string
}

type PickupMode = 'single' | 'reusable'

export interface DirectPickupShare extends DirectShare {
  readonly pickupPage: string
  readonly code: PairingCode
}

export interface DirectDirectoryEntry {
  readonly name: string
  readonly bytes: Uint8Array
}

export interface DirectStackOptions {
  readonly frontend?: ProductFrontendMode
}

export class DirectProductStack {
  readonly pickup = new NativePickupProxy(() => this.#requireRelayUrl())
  readonly #scenarioId: string
  readonly #observe: (event: DirectStackTrace) => void
  readonly #frontendMode: ProductFrontendMode
  readonly #processes: DirectProcess[] = []
  readonly #proxies: RelayCutProxy[] = []
  readonly #senderTracePaths = new WeakMap<DirectShare, string>()
  readonly #senders = new WeakMap<DirectShare, DirectProcess>()
  #rootDirectory: string | undefined
  #frontend: ProductFrontend | undefined
  #binaries: DirectBinaryPaths | undefined
  #relayUrl: string | undefined
  #senderSequence = 0
  baseURL = ''

  constructor(
    scenarioId: string,
    observe: (event: DirectStackTrace) => void = writeStructuredTrace,
    options: DirectStackOptions = {},
  ) {
    if (!/^[a-z0-9][a-z0-9-]{0,63}$/u.test(scenarioId)) {
      throw new TypeError('Direct browser scenario ID must be a stable portable token')
    }
    this.#scenarioId = scenarioId
    this.#observe = observe
    this.#frontendMode = options.frontend ?? 'built-bundle'
  }

  async start(): Promise<void> {
    if (this.#rootDirectory !== undefined) throw new Error('Direct product stack already started')
    this.#binaries = preparedDirectBinaryPaths()
    this.#rootDirectory = await mkdtemp(join(tmpdir(), 'windshare-browser-direct-'))
    try {
      await this.#startWebServer()
      await this.#startRelay()
    } catch (error) {
      const cleanup = await Promise.allSettled([this.dispose()])
      const cleanupErrors = cleanup.flatMap((result) =>
        result.status === 'rejected' ? [result.reason] : [])
      throw cleanupErrors.length === 0
        ? error
        : new AggregateError([error, ...cleanupErrors], 'Direct product stack startup failed')
    }
  }

  async createFile(name: string, bytes: Uint8Array): Promise<string> {
    const directory = await this.createDirectory('single-file', [{ name, bytes }])
    return join(directory, name)
  }

  async createDirectory(
    name: string,
    entries: readonly DirectDirectoryEntry[],
  ): Promise<string> {
    const root = this.#requireRoot()
    requirePathSegment(name, 'shared directory')
    const directory = join(root, 'shares', name)
    await mkdir(directory, { recursive: true })
    await Promise.all(entries.map(async (entry) => {
      requirePathSegment(entry.name, 'shared file')
      await writeFile(join(directory, entry.name), entry.bytes)
    }))
    return directory
  }

  async share(path: string, options: DirectShareOptions & { pickup: PickupMode }): Promise<DirectPickupShare>
  async share(path: string, options?: DirectShareOptions): Promise<DirectShare>
  async share(path: string, options: DirectShareOptions & { pickup?: PickupMode } = {}): Promise<DirectShare> {
    const binaries = this.#requireBinaries()
    const { relayProfile } = options
    const relayUrl = relayProfile?.url ?? this.#requireRelayUrl()
    const blockSizeBytes = options.blockSizeBytes ?? DIRECT_TEST_BLOCK_BYTES
    validateBlockSize(blockSizeBytes)
    this.#senderSequence += 1
    const operationId = `${this.#scenarioId}-sender-${this.#senderSequence}`
    const commandArguments = [
      'share',
      path,
      '--relay',
      relayUrl,
      '--front-url',
      this.baseURL,
      '--block-size',
      String(blockSizeBytes),
      '--split-key',
    ]
    if (options.pickup) {
      if (this.#frontendMode !== 'built-bundle') throw new Error('Pickup requires the production frontend')
      commandArguments.push(options.pickup === 'single' ? '--code' : '--reusable-code')
    }
    let senderTracePath: string | undefined
    if (options.senderTrace === true) {
      const traceDirectory = join(this.#requireRoot(), 'sender-traces')
      await mkdir(traceDirectory, { recursive: true })
      senderTracePath = join(traceDirectory, `${operationId}.ndjson`)
      commandArguments.push('--trace', senderTracePath)
    }
    // Keep test relay authority independent of the developer's saved profiles.
    const configPath = join(this.#requireRoot(), `${operationId}-config.json`)
    const profiles = relayProfile === undefined ? [] : [relayProfile]
    const configuration = { profiles, turn_services: options.turnServices, active_relays: profiles.map(({ url }) => url) }
    await writeFile(configPath, JSON.stringify(configuration), { mode: 0o600 })
    const sender = this.#track(new DirectProcess(binaries.wind, commandArguments, {
      cwd: REPOSITORY_ROOT,
      environment: { ...localGoEnvironment(), WINDSHARE_CONFIG_FILE: configPath },
      operationId,
      disclosure: { stdout: 'capability', stderr: 'private' },
    }))
    this.#trace(operationId, 'started')
    const wait = (pattern: RegExp) => sender.waitFor('stdout', pattern, {
      timeoutMilliseconds: PROCESS_READINESS_TIMEOUT_MILLISECONDS,
    })
    let share: DirectShare
    try {
      const [bare, key, pickup] = await Promise.all([
        wait(BARE_LINK_PATTERN),
        wait(SEPARATE_KEY_PATTERN),
        options.pickup && wait(PICKUP_PATTERN),
      ])
      const link = {
        bareLink: requiredCapture(bare, 1, 'bare share link'),
        key: requiredCapture(key, 1, 'separate capability key'),
      }
      share = Object.freeze(pickup ? {
        ...link,
        pickupPage: requiredCapture(pickup, 1, 'pickup page'),
        code: new PairingCode(requiredCapture(pickup, 2, 'pickup code')),
      } satisfies DirectPickupShare : link)
    } catch (error) {
      this.#trace(operationId, 'failed')
      throw error
    } finally {
      // The CLI publishes the link before registration. Erase both credentials
      // even if only the first publication succeeded.
      sender.consumeReadiness('stdout')
    }
    this.#trace(operationId, 'ready')
    this.#senders.set(share, sender)
    if (senderTracePath !== undefined) this.#senderTracePaths.set(share, senderTracePath)
    return share
  }

  async stopSharing(share: DirectShare): Promise<void> {
    const sender = this.#senders.get(share)
    if (sender === undefined) throw new TypeError('Direct share does not belong to this stack')
    await sender.stop(PROCESS_STOP_TIMEOUT_MILLISECONDS)
    this.#trace(sender.operationId, 'stopped')
  }

  async senderTraceRecords(share: DirectShare): Promise<readonly unknown[]> {
    const encoded = await this.senderTraceArtifact(share)
    return Object.freeze(
      encoded.trimEnd().split('\n')
        .filter((line) => line.length > 0)
        .map((line): unknown => JSON.parse(line) as unknown),
    )
  }

  async senderTraceArtifact(share: DirectShare): Promise<string> {
    const tracePath = this.#senderTracePaths.get(share)
    if (tracePath === undefined) {
      throw new TypeError('Direct share did not enable sender tracing')
    }
    const encoded = await readFile(tracePath, 'utf8')
    // The recorder owns newline-delimited record boundaries. Ignoring a trailing
    // partial write lets a live sender be observed without inventing invalid data.
    const completeBoundary = encoded.lastIndexOf('\n')
    return completeBoundary < 0 ? '' : encoded.slice(0, completeBoundary + 1)
  }

  async createRelayCutProxy(relayUrl = this.#requireRelayUrl(), bytesPerSecond?: number): Promise<RelayCutProxy> {
    const proxy = await RelayCutProxy.start(relayUrl, bytesPerSecond)
    this.#proxies.push(proxy)
    return proxy
  }

  diagnostic(): readonly string[] {
    return Object.freeze(this.#processes.map((process) => process.diagnostic()))
  }

  async dispose(): Promise<void> {
    const failures: unknown[] = []
    for (const proxy of [...this.#proxies].reverse()) {
      await proxy.close().catch((error) => failures.push(error))
    }
    this.#proxies.length = 0
    for (const process of [...this.#processes].reverse()) {
      try {
        await process.stop(PROCESS_STOP_TIMEOUT_MILLISECONDS)
        this.#trace(process.operationId, 'stopped')
      } catch (error) {
        this.#trace(process.operationId, 'failed')
        failures.push(error)
      }
    }
    this.#processes.length = 0
    if (this.#frontend !== undefined) {
      const operationId = `${this.#scenarioId}-frontend`
      try {
        await this.#frontend.close()
        this.#trace(operationId, 'stopped')
      } catch (error) {
        this.#trace(operationId, 'failed')
        failures.push(error)
      }
      this.#frontend = undefined
    }
    if (this.#rootDirectory !== undefined) {
      await rm(this.#rootDirectory, { recursive: true, force: true })
        .catch((error) => failures.push(error))
      this.#rootDirectory = undefined
    }
    if (failures.length === 1) throw failures[0]
    if (failures.length > 1) {
      throw new AggregateError(failures, 'Direct product stack cleanup failed')
    }
  }

  async #startWebServer(): Promise<void> {
    const operationId = `${this.#scenarioId}-frontend`
    this.#trace(operationId, 'started')
    try {
      this.#frontend = this.#frontendMode === 'dev-modules'
        ? await startDevModuleFrontend(join(this.#requireRoot(), 'vite-cache'))
        : await serveBuiltProductFrontend(
            preparedProductFrontendDirectory(this.#requireBinaries().directory),
            this.pickup,
          )
      this.baseURL = this.#frontend.url
      this.#trace(operationId, 'ready')
    } catch (error) {
      this.#trace(operationId, 'failed')
      throw error
    }
  }

  async #startRelay(): Promise<void> {
    const binaries = this.#requireBinaries()
    const stateDirectory = join(this.#requireRoot(), 'relay-state')
    await mkdir(stateDirectory, { recursive: true })
    const operationId = `${this.#scenarioId}-relay`
    const configuration = join(stateDirectory, 'node.json')
    await writeFile(configuration, JSON.stringify({
      listen: '127.0.0.1:0', database: join(stateDirectory, 'relay.sqlite'),
      identity_file: join(stateDirectory, 'identity.json'),
      origins: { kind: 'allowlist', origins: [this.baseURL] },
      stun: { udp_addresses: ['127.0.0.1:0'], admin_address: '127.0.0.1:0' },
      node: { services: { relay: true, stun: true }, relay_budget: null },
    }))
    const relay = this.#track(new DirectProcess(binaries.relay, ['--config', configuration], {
      cwd: REPOSITORY_ROOT,
      environment: localGoEnvironment(),
      operationId,
      disclosure: { stdout: 'private', stderr: 'safe' },
    }))
    this.#trace(operationId, 'started')
    let ready: RegExpMatchArray
    try {
      ready = await relay.waitFor('stdout', RELAY_LISTENING_PATTERN, {
        timeoutMilliseconds: PROCESS_READINESS_TIMEOUT_MILLISECONDS,
      })
    } catch (error) {
      this.#trace(operationId, 'failed')
      throw error
    }
    const readiness = JSON.parse(ready[0]) as { endpoint?: unknown }
    if (typeof readiness.endpoint !== 'string') throw new Error('Native relay readiness omitted its endpoint')
    // Clients take a base URL and append /v2/ws; native readiness reports the full endpoint.
    const endpoint = new URL(readiness.endpoint)
    if (endpoint.pathname !== '/v2/ws') throw new Error('Unexpected native test relay path')
    this.#relayUrl = endpoint.origin
    this.#trace(operationId, 'ready')
  }

  #track(process: DirectProcess): DirectProcess {
    this.#processes.push(process)
    return process
  }

  #trace(operationId: string, milestone: DirectStackTrace['milestone']): void {
    try {
      this.#observe(Object.freeze({
        component: 'browser-direct-stack',
        scenarioId: this.#scenarioId,
        operationId,
        milestone,
      }))
    } catch {
      // Test diagnostics cannot own process or product lifecycle.
    }
  }

  #requireRoot(): string {
    if (this.#rootDirectory === undefined) throw new Error('Direct product stack is not started')
    return this.#rootDirectory
  }

  #requireBinaries(): DirectBinaryPaths {
    if (this.#binaries === undefined) throw new Error('Direct product binaries are unavailable')
    return this.#binaries
  }

  #requireRelayUrl(): string {
    if (this.#relayUrl === undefined) throw new Error('Direct product relay is unavailable')
    return this.#relayUrl
  }
}

export class RelayCutProxy {
  readonly url: string
  readonly #server: Server
  readonly #connections = new Set<readonly [Socket, Socket]>()
  #closed = false
  #paused = false

  private constructor(server: Server, url: string) {
    this.#server = server
    this.url = url
  }

  static async start(upstreamUrl: string, bytesPerSecond?: number): Promise<RelayCutProxy> {
    const upstream = new URL(upstreamUrl)
    const port = Number(upstream.port)
    if (upstream.protocol !== 'ws:' || upstream.hostname === '' || !Number.isInteger(port)) {
      throw new TypeError('Relay cut proxy requires an explicit ws:// endpoint')
    }
    const holder: { value?: RelayCutProxy } = {}
    const server = createServer((client) => {
      const proxy = holder.value
      if (proxy === undefined) client.destroy()
      else proxy.#forward(client, upstream.hostname, port, bytesPerSecond)
    })
    await new Promise<void>((resolveListen, rejectListen) => {
      server.once('error', rejectListen)
      server.listen(0, '127.0.0.1', () => {
        server.off('error', rejectListen)
        resolveListen()
      })
    })
    const address = server.address()
    if (address === null || typeof address === 'string') {
      server.close()
      throw new Error('Relay cut proxy did not expose a listener')
    }
    const proxy = new RelayCutProxy(server, `ws://127.0.0.1:${address.port}`)
    holder.value = proxy
    return proxy
  }

  async cut(): Promise<void> {
    if (this.#closed) return
    this.#closed = true
    this.setAvailable(false)
    await new Promise<void>((resolveClose, rejectClose) => {
      this.#server.close((error) => error === undefined ? resolveClose() : rejectClose(error))
    })
  }

  setAvailable(available: boolean): void {
    this.#paused = !available
    if (available) return
    for (const [client, upstream] of this.#connections) {
      client.destroy()
      upstream.destroy()
    }
  }

  async close(): Promise<void> {
    await this.cut()
  }

  #forward(client: Socket, host: string, port: number, bytesPerSecond?: number): void {
    if (this.#closed || this.#paused) {
      client.destroy()
      return
    }
    const upstream = connect({ host, port })
    const pair = [client, upstream] as const
    this.#connections.add(pair)
    const request = new RelayRequestProxy(host, port)
    let timer: ReturnType<typeof setTimeout> | undefined
    const throttle = bytesPerSecond === undefined ? undefined : new Transform({
      transform(chunk: Buffer, _encoding, callback) {
        timer = setTimeout(callback, Math.ceil(chunk.length * 1000 / bytesPerSecond), null, chunk)
      },
    })
    let settled = false
    const settle = () => {
      if (settled) return
      settled = true
      this.#connections.delete(pair)
      clearTimeout(timer)
      throttle?.destroy()
      request.destroy()
      client.destroy()
      upstream.destroy()
    }
    client.on('error', settle).on('close', settle)
    upstream.on('error', settle).on('close', settle)
    request.on('error', settle)
    client.pipe(request).pipe(upstream)
    if (throttle) upstream.pipe(throttle.on('error', settle)).pipe(client)
    else upstream.pipe(client)
  }
}

export function capabilityUrl(share: DirectShare, relayUrl?: string): string {
  const receiver = new URL(relayReceiverUrl(share, relayUrl))
  receiver.hash = share.key
  return receiver.toString()
}

export function relayReceiverUrl(share: DirectShare, relayUrl?: string): string {
  const receiver = new URL(share.bareLink)
  if (relayUrl !== undefined) {
    receiver.searchParams.delete('r')
    receiver.searchParams.append('r', relayUrl)
  }
  return receiver.toString()
}

function localGoEnvironment(): NodeJS.ProcessEnv {
  return { ...process.env, GOTOOLCHAIN: 'local', GOWORK: 'off' }
}

function requirePathSegment(value: string, label: string): void {
  if (value.length === 0 || value === '.' || value === '..' || value.includes('/') || value.includes('\\')) {
    throw new TypeError(`${label} name must be one path segment`)
  }
}

function validateBlockSize(value: number): void {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new TypeError('Direct sender block size must be a positive safe integer')
  }
}

function requiredCapture(match: RegExpMatchArray, index: number, label: string): string {
  const value = match[index]
  if (value === undefined || value.length === 0) throw new Error(`${label} is missing`)
  return value
}

function writeStructuredTrace(event: DirectStackTrace): void {
  console.info(JSON.stringify(event))
}
