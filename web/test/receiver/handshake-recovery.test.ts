import { createCipheriv, createHash, createPrivateKey, createPublicKey, diffieHellman, hkdfSync, sign } from 'node:crypto'
import { encode, rfc8949EncodeOptions } from 'cborg'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import { openShareDescriptor } from '../../src/catalog/records'
import {
  CatalogProtocolError,
  decodePreloadedRootPage,
  seedPreloadedRootPage,
} from '../../src/catalog/root-preload'
import { CborError } from '../../src/protocol/cbor'
import { ProtocolViolationError } from '../../src/protocol/error'
import type { FrameChannel } from '../../src/contracts/channel'
import { BrowserSessionFactory } from '../../src/receiver/session-factory'
import { ReceiverReconnectSupervisor } from '../../src/receiver/supervisor'
import { systemReconnectClock } from '../../src/receiver/recovery-clock'
import type { ReceiverConnectionSnapshot } from '../../src/receiver/connection-state'
import {
  InitialDescriptorAuthenticationError,
  isDescriptorAuthenticationFailure,
  isTerminalRecoveryFailure,
  recoveryBandwidthWait,
} from '../../src/receiver/recovery-failure'
import { SessionHandshakeTimeoutError } from '../../src/session/runtime-types'
import { SESSION_HANDSHAKE_TIMEOUT_MILLISECONDS } from '../../src/session/runtime'
import {
  CLIENT_HELLO_BYTES,
  CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD,
  TranscriptError,
} from '../../src/session/transcript'
import * as relayReceiver from '../../src/transport/relay/receiver'
import type { RelayReceiverConnection } from '../../src/transport/relay/receiver'
import { decodeDescriptorDelivery, RELAY_ERROR } from '../../src/transport/relay/protocol'
import { joinBrowserRelays } from '../../src/receiver/browser-join'
import { InitialJoinControl, type InitialJoinState } from '../../src/receiver/initial-join'
import type { RecoveryObservation } from '../../src/receiver/recovery-observation'
import { b64ToBytes, loadVectorFile, type VectorCase } from '../vectors'
import { descriptorObjectVector } from '../protocol/delivery-vectors'
import { identity, namedCase } from '../protocol/r0-contract-support'
import { deferred } from './v2-supervisor-fixture'

type Response = 'silent' | 'valid' | 'signature' | 'version' | 'key-agreement'
interface TranscriptVector extends VectorCase { readonly serverBodyB64: string }
interface RootPreloadVector extends VectorCase {
  readonly senderPrivateB64: string
  readonly senderPublicB64: string
  readonly sessionAuthKeyB64: string
  readonly rootPreloadPlaintextB64: string
}
const sessionCases = loadVectorFile(
  new URL('../../../core/testvectors/v2-session.json', import.meta.url),
).cases
const transcript = namedCase<TranscriptVector>(sessionCases, 'sender-authenticated-x25519-transcript')
const preloadVector = namedCase<RootPreloadVector>(
  sessionCases,
  'sender-authenticated-x25519-transcript-with-root-preload',
)
const signingSeed = (identity as typeof identity & { readonly senderSeedB64: string }).senderSeedB64
const signingKey = createPrivateKey({
  key: Buffer.concat([Buffer.from('302e020100300506032b657004220420', 'hex'), Buffer.from(signingSeed, 'base64')]),
  format: 'der', type: 'pkcs8',
})
const senderX25519Private = createPrivateKey({
  key: Buffer.concat([Buffer.from('302e020100300506032b656e04220420', 'hex'), Buffer.from(preloadVector.senderPrivateB64, 'base64')]),
  format: 'der', type: 'pkcs8',
})
const X25519_SPKI_PREFIX = Buffer.from('302a300506032b656e032100', 'hex')

function sealServerHelloWithPreload(clientHello: Uint8Array, shareInstance: Uint8Array, preloadPlaintext: Uint8Array): Uint8Array {
  const body = b64ToBytes(transcript.serverBodyB64)
  body.set(createHash('sha256').update(clientHello).digest(), 5)
  body.set(b64ToBytes(preloadVector.senderPublicB64), 69)
  new DataView(body.buffer, body.byteOffset, body.byteLength).setUint32(109, preloadPlaintext.byteLength + 16, false)
  const preimage = Buffer.concat([Buffer.from('windshare/v2 server-hello\0'), createHash('sha256').update(body).digest()])
  const header = Uint8Array.from(Buffer.concat([body, sign(null, preimage, signingKey)]))
  const shared = diffieHellman({
    privateKey: senderX25519Private,
    publicKey: createPublicKey({ key: Buffer.concat([X25519_SPKI_PREFIX, Buffer.from(clientHello.subarray(70, 102))]), format: 'der', type: 'spki' }),
  })
  const transcriptHash = createHash('sha256').update(Buffer.concat([clientHello, header])).digest()
  const protocolSessionId = createHash('sha256').update(Buffer.concat([Buffer.from('windshare/v2 protocol-session\0'), transcriptHash])).digest().subarray(0, 16)
  const handshakeSecret = Buffer.from(hkdfSync('sha256', shared, b64ToBytes(preloadVector.sessionAuthKeyB64), Buffer.concat([Buffer.from('windshare/v2 handshake\0'), transcriptHash]), 32))
  const rootKey = Buffer.from(hkdfSync('sha256', handshakeSecret, new Uint8Array(0), Buffer.concat([Buffer.from('windshare/v2 handshake/root-catalog\0'), transcriptHash]), 32))
  const ctLenBytes = Buffer.alloc(4)
  ctLenBytes.writeUInt32BE(preloadPlaintext.byteLength + 16, 0)
  const aad = Buffer.concat([Buffer.from('windshare/v2 handshake/root-catalog\0'), Buffer.of(body[4]!), shareInstance, protocolSessionId, ctLenBytes])
  const cipher = createCipheriv('aes-256-gcm', rootKey, new Uint8Array(12))
  cipher.setAAD(aad)
  return Uint8Array.from(Buffer.concat([header, cipher.update(preloadPlaintext), cipher.final(), cipher.getAuthTag()]))
}

class HandshakeChannel implements FrameChannel {
  readonly availability = new AbortController()
  readonly unavailable = this.availability.signal
  readonly frames: ReadableStream<Uint8Array>
  readonly helloSent = deferred<void>()
  state: FrameChannel['state'] = 'open'
  readonly capacityPressure = { remainingMilliseconds: 0, cleared: false, subscribeClearance: () => () => undefined }
  #clientHello!: Uint8Array
  #controller!: ReadableStreamDefaultController<Uint8Array>
  readonly #response: Response
  readonly #customReply: ((clientHello: Uint8Array) => Uint8Array) | undefined

  constructor(response: Response, customReply?: (clientHello: Uint8Array) => Uint8Array) {
    this.#response = response
    this.#customReply = customReply
    this.frames = new ReadableStream({ start: controller => { this.#controller = controller } })
  }

  get clientHello(): Uint8Array { return this.#clientHello }

  async send(clientHello: Uint8Array, signal?: AbortSignal): Promise<void> {
    signal?.throwIfAborted()
    this.#clientHello = clientHello
    if (this.#customReply !== undefined) this.#controller.enqueue(this.#customReply(clientHello))
    else if (this.#response !== 'silent') this.reply(this.#response)
    this.helloSent.resolve()
  }

  reply(response: Exclude<Response, 'silent'> = 'valid'): void {
    const body = b64ToBytes(transcript.serverBodyB64)
    body.set(createHash('sha256').update(this.#clientHello).digest(), 5)
    if (response === 'version') body[4] = 2
    if (response === 'key-agreement') body.fill(0, 69, 101)
    const preimage = Buffer.concat([Buffer.from('windshare/v2 server-hello\0'), createHash('sha256').update(body).digest()])
    const signature = sign(null, preimage, signingKey)
    if (response === 'signature') signature[0] = signature[0]! ^ 1
    this.#controller.enqueue(Uint8Array.from(Buffer.concat([body, signature])))
  }

  async sendTerminal(frame: Uint8Array, signal?: AbortSignal): Promise<void> { await this.send(frame, signal) }

  disconnect(): void { this.#controller.error(new Error('Transport went away')) }

  async close(): Promise<void> {
    if (this.state === 'closed') return
    this.state = 'closed'
    this.availability.abort(new Error('Channel closed'))
    try { this.#controller.close() } catch { /* Admission or lane teardown already cancelled its reader. */ }
  }
}

async function shareFixture() {
  const capability = { suite: 2 as const, readSecret: b64ToBytes(identity.readSecretB64).slice(),
    pkHash: b64ToBytes(identity.pkHashB64).slice(), shareIdRaw: b64ToBytes(identity.shareIdRawB64).slice(), shareId: identity.shareId }
  const descriptorObject = b64ToBytes(descriptorObjectVector.objectB64).slice()
  const descriptor = await openShareDescriptor(descriptorObject, capability)
  return { capability, descriptorObject, descriptor }
}

async function factoryFixture() {
  const { capability, descriptorObject, descriptor } = await shareFixture()
  const channels: HandshakeChannel[] = []
  const control = { response: 'valid' as Response, dialed: deferred<HandshakeChannel>() }
  const factory = new BrowserSessionFactory({ relayBases: ['https://relay.example'], capability, descriptor, descriptorObject,
    dialRelay: async () => {
      const channel = new HandshakeChannel(control.response)
      channels.push(channel)
      control.dialed.resolve(channel)
      control.dialed = deferred<HandshakeChannel>()
      return { endpoint: {} as RelayReceiverConnection['endpoint'], relaySessionId: new Uint8Array(8),
        descriptorObject, channel, close: () => channel.close() }
    },
  })
  return { factory, descriptor, channels, control }
}

async function noopRootPreload(): Promise<undefined> {
  return undefined
}

async function initialJoinFixture(candidates: Readonly<Record<string, HandshakeChannel>>, allowDial?: Promise<void>) {
  const { capability, descriptorObject } = await shareFixture()
  const dial = vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async base => {
    if (allowDial !== undefined) await allowDial
    const channel = candidates[base]!
    return { endpoint: {} as RelayReceiverConnection['endpoint'], relaySessionId: new Uint8Array(8),
      descriptorObject, channel, close: () => channel.close() }
  })
  const parent = new AbortController()
  const control = new InitialJoinControl()
  const states: InitialJoinState[] = []
  const observations: RecoveryObservation[] = []
  const task = joinBrowserRelays({
    relayBases: Object.keys(candidates),
    capability,
    signal: parent.signal,
    decodeRootPreload: noopRootPreload,
    control,
    clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
    onState: state => { states.push(state) },
    observe: observation => { observations.push(observation) },
  })
  void task.catch(() => undefined)
  return { parent, control, task, dial, states, observations }
}

afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

describe('initial browser handshake under relay congestion', () => {
  it.each(['queued', 'alternate'] as const)('accepts the %s relay during bounded capacity waiting', async winner => {
    vi.useFakeTimers()
    const channels = { queued: new HandshakeChannel('silent'), alternate: new HandshakeChannel('silent') }
    const fixture = await initialJoinFixture(channels)
    await Promise.all(Object.values(channels).map(channel => channel.helloSent.promise))
    channels.queued.capacityPressure.remainingMilliseconds = 15_000

    await vi.advanceTimersByTimeAsync(20_000)
    expect(fixture.states.at(-1)).toEqual({ kind: 'connecting', mode: 'initial', congestion: 'bandwidth' })
    expect(fixture.dial).toHaveBeenCalledTimes(2)
    expect(channels.queued.state).toBe('open')
    channels[winner].reply()

    const joined = await fixture.task
    expect(joined.relayBase).toBe(winner)
    await joined.session.close()
    await joined.relay.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('keeps the fast retry deadline for a handshake with no capacity evidence', async () => {
    vi.useFakeTimers()
    const channel = new HandshakeChannel('silent')
    const fixture = await initialJoinFixture({ relay: channel })
    await channel.helloSent.promise

    await vi.advanceTimersByTimeAsync(14_999)
    expect(channel.state).toBe('open')
    await vi.advanceTimersByTimeAsync(1)
    expect(channel.state).toBe('closed')
    expect(fixture.observations.some(event => event.waitReason === 'bandwidth')).toBe(false)
    fixture.parent.abort()
    await expect(fixture.task).rejects.toBe(fixture.parent.signal.reason)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('limits a congested handshake and pauses with its capacity cooldown deadline', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(0)
    const channel = new HandshakeChannel('silent')
    const allowDial = deferred<void>()
    const fixture = await initialJoinFixture({ relay: channel }, allowDial.promise)
    // Dialing spends part of the initial window, so it ends before the handshake's own timeout.
    await vi.advanceTimersByTimeAsync(5_000)
    allowDial.resolve()
    await channel.helloSent.promise
    channel.capacityPressure.remainingMilliseconds = 15_000

    await vi.advanceTimersByTimeAsync(24_999)
    expect(channel.state).toBe('open')
    await vi.advanceTimersByTimeAsync(1)
    expect(channel.state).toBe('closed')
    const failure = fixture.observations.find(event => event.transition === 'attempt_failed')?.failure
    expect(recoveryBandwidthWait(failure)).toBe(15_000)
    expect(fixture.states.at(-1)).toEqual({ kind: 'paused', reason: 'bandwidth', cooldownUntil: 45_000 })
    fixture.control.request('retry')
    await vi.advanceTimersByTimeAsync(14_999)
    expect(fixture.dial).toHaveBeenCalledTimes(1)
    expect(fixture.states.at(-1)).toEqual({ kind: 'paused', reason: 'bandwidth', cooldownUntil: 45_000 })
    await vi.advanceTimersByTimeAsync(1)
    fixture.control.request('retry')
    await vi.advanceTimersByTimeAsync(0)
    expect(fixture.dial).toHaveBeenCalledTimes(2)
    fixture.parent.abort()
    await expect(fixture.task).rejects.toBe(fixture.parent.signal.reason)
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('production browser handshake recovery', () => {
  it('retries a starting independent relay within the first window after another relay denies access', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(0)
    const { capability, descriptorObject, descriptor } = await shareFixture()
    const channel = new HandshakeChannel('valid')
    const denied = new relayReceiver.RelayReceiverError('Access denied', { relayError: {
      code: RELAY_ERROR.accessDenied, retryAfterMilliseconds: 0,
    } })
    const dial = vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async base => {
      if (base === 'official') throw denied
      if (Date.now() < 1_000) throw new relayReceiver.RelayReceiverError('Share is starting', { relayError: {
        code: RELAY_ERROR.starting, retryAfterMilliseconds: 250,
      } })
      return { endpoint: {} as RelayReceiverConnection['endpoint'], relaySessionId: new Uint8Array(8),
        descriptorObject, channel, close: () => channel.close() }
    })
    const parent = new AbortController()
    const control = new InitialJoinControl()
    const states: InitialJoinState[] = []
    const task = joinBrowserRelays({
      relayBases: ['official', 'independent'],
      capability,
      signal: parent.signal,
      decodeRootPreload: noopRootPreload,
      control,
      clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
      onState: state => states.push(state),
    })
    const outcome = task.then(joined => ({ joined }), error => ({ error: error as unknown }))
    try {
      await vi.advanceTimersByTimeAsync(200)
      control.request('retry')
      await vi.advanceTimersByTimeAsync(49)
      expect(dial).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(1)
      expect(dial).toHaveBeenCalledTimes(3)

      await vi.advanceTimersByTimeAsync(1_450)
      expect(channel.state).toBe('open')
      expect(states.some(state => state.kind === 'paused')).toBe(false)
      expect(dial.mock.calls.filter(([base]) => base === 'official')).toHaveLength(1)
      // Handoff to the connected receiver must carry the already observed refusal.
      const result = await outcome
      if ('error' in result) throw result.error
      expect(result.joined.relayBase).toBe('independent')
      const factory = new BrowserSessionFactory({ relayRecovery: result.joined.relayRecovery,
        capability, descriptor, descriptorObject })
      try {
        await expect(factory.attachRelay(result.joined.session, parent.signal, 'official'))
          .rejects.toBe(denied)
        expect(dial.mock.calls.filter(([base]) => base === 'official')).toHaveLength(1)
      } finally { factory.close() }
    } finally {
      parent.abort()
      const result = await outcome
      if ('joined' in result) await result.joined.session.close()
      await channel.close()
    }
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['malformed', 'signature'] as const)('joins through a healthy relay after another supplies %s data', async failure => {
    vi.useFakeTimers()
    const { capability, descriptorObject } = await shareFixture()
    const healthy = new HandshakeChannel('valid')
    const ready = deferred<void>()
    const rejected = deferred<void>()
    const invalidObject = descriptorObject.slice()
    invalidObject[invalidObject.length - 1] = invalidObject.at(-1)! ^ 1
    let healthySignal: AbortSignal | undefined
    const dial = vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async (base, _key, options) => {
      if (base === 'invalid') {
        if (failure === 'malformed') {
          rejected.resolve()
          decodeDescriptorDelivery(Uint8Array.of(0))
        }
        return { endpoint: {} as RelayReceiverConnection['endpoint'], relaySessionId: new Uint8Array(8),
          descriptorObject: invalidObject, channel: new HandshakeChannel('silent'),
          close: async () => { rejected.resolve() } }
      }
      healthySignal = options?.signal
      await ready.promise
      return { endpoint: {} as RelayReceiverConnection['endpoint'], relaySessionId: new Uint8Array(8),
        descriptorObject, channel: healthy, close: () => healthy.close() }
    })
    const parent = new AbortController()
    const outcome = joinBrowserRelays({
      relayBases: ['invalid', 'healthy'],
      capability,
      signal: parent.signal,
      decodeRootPreload: noopRootPreload,
    }).then(
      value => ({ value }), error => ({ error }),
    )
    try {
      await rejected.promise
      await vi.advanceTimersByTimeAsync(0)
      expect(healthySignal?.aborted).toBe(false)
      ready.resolve()
      const result = await outcome
      expect(result).toHaveProperty('value')
      if (!('value' in result)) throw result.error
      expect(result.value.relayBase).toBe('healthy')
      expect(result.value.session.isClosed).toBe(false)
      expect(dial).toHaveBeenCalledTimes(2)
    } finally {
      parent.abort()
      ready.resolve()
      const result = await outcome
      if ('value' in result) await result.value.session.close()
      await healthy.close()
    }
    expect(vi.getTimerCount()).toBe(0)
  })

  it('keeps the existing operation and content authority after a missing ServerHello deadline, then recovers', async () => {
    vi.useFakeTimers()
    const { factory, descriptor, channels, control } = await factoryFixture()
    const initial = await factory.connectFresh(new AbortController().signal)
    const errors: unknown[] = []
    const supervisor = new ReceiverReconnectSupervisor({ descriptor, initial, sessionFactory: factory,
      clock: systemReconnectClock, nativePeerUsable: () => false, onRecoveryError: error => errors.push(error) })
    const content = supervisor.content
    const states: ReceiverConnectionSnapshot[] = []
    supervisor.connection.subscribe(state => states.push(state))
    const activation = supervisor.beginConnectivity('download')
    try {
      control.response = 'silent'
      const stalledDial = control.dialed.promise
      channels[0]!.disconnect()
      const stalled = await stalledDial
      await stalled.helloSent.promise
      let resumed = false
      const operation = supervisor.execute(undefined, async () => { resumed = true; return 'same-operation' })
      operation.catch(() => undefined)
      await vi.advanceTimersByTimeAsync(SESSION_HANDSHAKE_TIMEOUT_MILLISECONDS)
      expect(errors).toHaveLength(1)
      expect(errors[0]).toMatchObject({ cause: expect.any(SessionHandshakeTimeoutError) })
      expect(isTerminalRecoveryFailure(errors[0])).toBe(false)
      expect(states.at(-1)?.kind).toBe('reconnecting')
      expect(supervisor.generationId).toBe(1)
      expect(resumed).toBe(false)
      expect(stalled.state).toBe('closed')
      expect(supervisor.content).toBe(content)
      expect(activation.routes.active).toBe(true)
      control.response = 'valid'
      supervisor.requestReconnect()
      await expect(operation).resolves.toMatchObject({ value: 'same-operation' })
      expect(supervisor.generationId).toBe(2)
      expect(states.at(-1)?.kind).toBe('connected')
      expect(supervisor.content).toBe(content)
      expect(channels).toHaveLength(3)
    } finally {
      activation.close()
      await supervisor.close()
    }
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['signature', 'version', 'key-agreement'] as const)('keeps received %s faults terminal', async response => {
    const { factory, control, channels } = await factoryFixture()
    control.response = response
    try {
      const error: unknown = await factory.connectFresh(new AbortController().signal).catch((cause: unknown) => cause)
      expect(error).toMatchObject({ cause: { name: 'TranscriptError' } })
      expect(isTerminalRecoveryFailure(error)).toBe(true)
      expect(channels[0]!.state).toBe('closed')
    } finally { factory.close() }
  })

  it('promotes unproven initial descriptor auth failure but keeps later waves non-capability errors once a descriptor authenticated', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(0)
    const { capability, descriptorObject } = await shareFixture()
    const corrupted = descriptorObject.slice()
    // Flip a byte inside the ciphertext/tag region (past the 8B header + 12B nonce)
    // so envelope parsing succeeds and AES-GCM authentication fails.
    corrupted[24] = corrupted[24]! ^ 0xff

    const unprovenDial = vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async () => ({
      endpoint: {} as RelayReceiverConnection['endpoint'],
      relaySessionId: new Uint8Array(8),
      descriptorObject: corrupted,
      channel: new HandshakeChannel('silent'),
      close: async () => undefined,
    }))
    const unprovenErr: unknown = await joinBrowserRelays({
      relayBases: ['relay-a', 'relay-b'],
      capability,
      signal: new AbortController().signal,
      decodeRootPreload: noopRootPreload,
    }).catch((cause: unknown) => cause)
    expect(unprovenDial).toHaveBeenCalledTimes(2)
    expect(unprovenErr).toBeInstanceOf(InitialDescriptorAuthenticationError)
    expect(isDescriptorAuthenticationFailure((unprovenErr as Error).cause)).toBe(true)
    unprovenDial.mockRestore()

    let attempt = 0
    const wave0Closed = deferred<void>()
    vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async () => {
      attempt += 1
      const channel = new HandshakeChannel('silent')
      if (attempt === 1) {
        // Wave 0 authenticates the descriptor, then the handshake drops transiently.
        void channel.helloSent.promise.then(() => { channel.disconnect() })
        return {
          endpoint: {} as RelayReceiverConnection['endpoint'],
          relaySessionId: new Uint8Array(8),
          descriptorObject,
          channel,
          close: async () => { await channel.close(); wave0Closed.resolve() },
        }
      }
      // Wave 1 serves a corrupted descriptor after the key was already proven.
      return {
        endpoint: {} as RelayReceiverConnection['endpoint'],
        relaySessionId: new Uint8Array(8),
        descriptorObject: corrupted,
        channel,
        close: () => channel.close(),
      }
    })
    const outcome = joinBrowserRelays({
      relayBases: ['relay-a'],
      capability,
      signal: new AbortController().signal,
      decodeRootPreload: noopRootPreload,
      clock: { now: () => Date.now(), sleep: systemReconnectClock.sleep },
    }).then(
      () => undefined,
      (cause: unknown) => cause,
    )
    await wave0Closed.promise
    await vi.advanceTimersByTimeAsync(500)
    const provenErr = await outcome
    expect(attempt).toBe(2)
    expect(provenErr).not.toBeInstanceOf(InitialDescriptorAuthenticationError)
    expect(isDescriptorAuthenticationFailure(provenErr)).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('initial browser handshake root preload', () => {
  it('requests root preload during initial join and omits it during reconnect replacement', async () => {
    const initialChannel = new HandshakeChannel('valid')
    const initial = await initialJoinFixture({ 'https://relay.example': initialChannel })
    const joined = await initial.task
    try {
      expect(initialChannel.clientHello.byteLength).toBe(CLIENT_HELLO_BYTES)
      expect(initialChannel.clientHello[5]).toBe(CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD)
    } finally {
      await joined.session.close()
      await joined.relay.close()
    }

    const { factory, channels } = await factoryFixture()
    const fresh = await factory.connectFresh(new AbortController().signal)
    try {
      expect(channels).toHaveLength(1)
      expect(channels[0]!.clientHello.byteLength).toBe(CLIENT_HELLO_BYTES)
      expect(channels[0]!.clientHello[5]).toBe(0)
    } finally {
      await fresh.session.close()
      await fresh.relay.close()
      factory.close()
    }
  })

  it('isolates pure root preload decoding across racing relays without allocating stores per attempt', async () => {
    const { capability, descriptorObject, descriptor } = await shareFixture()
    const validPreload = b64ToBytes(preloadVector.rootPreloadPlaintextB64)
    const collidingPreload = Uint8Array.from(encode(new Map<number, unknown>([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, new Uint8Array(16).fill(0x88)],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [7, [
        [2, new Uint8Array(16).fill(0x66), 'Readme.txt', 10, 1700000100, 0, 1],
        [2, new Uint8Array(16).fill(0x77), 'readme.txt', 10, 1700000100, 0, 1],
      ]],
      [8, 0],
    ]), rfc8949EncodeOptions))

    // Three relays race concurrently: one returns a colliding-name preload while two healthy
    // relays deliver valid preloads. Hostile relays fail closed during handshake and only the
    // winning relay's decoded page is returned for post-join catalog store seeding.
    const hostile = new HandshakeChannel('valid', ch => sealServerHelloWithPreload(ch, descriptor.shareInstance, collidingPreload))
    const healthyA = new HandshakeChannel('valid', ch => sealServerHelloWithPreload(ch, descriptor.shareInstance, validPreload))
    const healthyB = new HandshakeChannel('valid', ch => sealServerHelloWithPreload(ch, descriptor.shareInstance, validPreload))
    const channels: Readonly<Record<string, HandshakeChannel>> = {
      'https://hostile.example': hostile,
      'https://healthy-a.example': healthyA,
      'https://healthy-b.example': healthyB,
    }
    vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async base => {
      const channel = channels[base]!
      return {
        endpoint: {} as RelayReceiverConnection['endpoint'],
        relaySessionId: new Uint8Array(8),
        descriptorObject,
        channel,
        close: () => channel.close(),
      }
    })

    const joined = await joinBrowserRelays({
      relayBases: Object.keys(channels),
      capability,
      signal: new AbortController().signal,
      decodeRootPreload: decodePreloadedRootPage,
    })
    const store = new MemoryCatalogPageStore()
    try {
      expect(joined.relayBase).not.toBe('https://hostile.example')
      expect(joined.preloadedRoot).toBeDefined()
      const committed = seedPreloadedRootPage(store, joined.descriptor, joined.preloadedRoot!)
      expect(committed.entryCount).toBe(2)
      const page0 = store.loadPage(committed, 0)
      expect(page0?.entries.map(entry => entry.name)).toEqual(['photos', 'readme.txt'])
    } finally {
      store.close()
      await joined.session.close()
      await joined.relay.close()
    }
  })

  it('fails closed immediately without retrying when every relay delivers a hostile root preload', async () => {
    const { capability, descriptorObject, descriptor } = await shareFixture()
    const collidingPreload = Uint8Array.from(encode(new Map<number, unknown>([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, new Uint8Array(16).fill(0x88)],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [7, [
        [2, new Uint8Array(16).fill(0x66), 'Readme.txt', 10, 1700000100, 0, 1],
        [2, new Uint8Array(16).fill(0x77), 'readme.txt', 10, 1700000100, 0, 1],
      ]],
      [8, 0],
    ]), rfc8949EncodeOptions))
    const dial = vi.spyOn(relayReceiver, 'dialRelayReceiver').mockImplementation(async () => {
      const channel = new HandshakeChannel('valid', ch =>
        sealServerHelloWithPreload(ch, descriptor.shareInstance, collidingPreload))
      return {
        endpoint: {} as RelayReceiverConnection['endpoint'],
        relaySessionId: new Uint8Array(8),
        descriptorObject,
        channel,
        close: () => channel.close(),
      }
    })

    const error: unknown = await joinBrowserRelays({
      relayBases: ['https://relay.example'],
      capability,
      signal: new AbortController().signal,
      decodeRootPreload: decodePreloadedRootPage,
    }).catch((cause: unknown) => cause)

    expect(dial).toHaveBeenCalledOnce()
    expect(isTerminalRecoveryFailure(error)).toBe(true)
    const handshakeFailure = (error as { cause?: unknown }).cause
    expect(handshakeFailure).toBeInstanceOf(TranscriptError)
    expect((handshakeFailure as TranscriptError).code).toBe('root_preload_catalog_invalid')
    expect((handshakeFailure as TranscriptError).cause).toBeInstanceOf(CatalogProtocolError)
    expect((handshakeFailure as TranscriptError).cause).toBeInstanceOf(ProtocolViolationError)
    expect((handshakeFailure as TranscriptError).cause).not.toBeInstanceOf(CborError)
  })
})
