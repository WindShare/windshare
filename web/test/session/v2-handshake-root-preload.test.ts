import {
  createCipheriv,
  createHash,
  createPrivateKey,
  createPublicKey,
  diffieHellman,
  hkdfSync,
  sign,
} from 'node:crypto'
import { encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it, vi } from 'vitest'

import { projectProtocolTraceEvent } from '../../src/application/diagnostics/protocol-trace'
import { CatalogClient, CatalogClientError } from '../../src/catalog/client'
import { MemoryCatalogPageStore } from '../../src/catalog/page-store'
import { openShareDescriptor, type CatalogPage, type ShareDescriptor } from '../../src/catalog/records'
import {
  CatalogProtocolError,
  decodePreloadedRootPage,
  seedPreloadedRootPage,
} from '../../src/catalog/root-preload'
import type { FrameChannel } from '../../src/contracts/channel'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { CborError } from '../../src/protocol/cbor'
import { ProtocolViolationError } from '../../src/protocol/error'
import { isTerminalRecoveryFailure } from '../../src/receiver/recovery-failure'
import type { ProtocolTraceEvent, ProtocolTraceSource } from '../../src/session/diagnostics'
import { ReceiverSessionRuntime, type ReceiverRootPreload } from '../../src/session/runtime'
import {
  CLIENT_HELLO_BYTES,
  CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD,
  createReceiverHandshake,
  MAX_HANDSHAKE_ROOT_PRELOAD_BYTES,
  SERVER_HELLO_HEADER_BYTES,
  TranscriptError,
} from '../../src/session/transcript'
import { SESSION_WIRE_VERSION } from '../../src/session/version'
import { loadVectorFile, type VectorCase } from '../vectors'

interface IdentityVector extends VectorCase {
  readonly readSecretB64: string
  readonly pkHashB64: string
  readonly shareIdRawB64: string
  readonly shareId: string
  readonly shareInstanceB64: string
  readonly senderSeedB64: string
}

interface DescriptorVector extends VectorCase {
  readonly objectB64: string
}

interface RootPreloadVector extends VectorCase {
  readonly receiverPrivateB64: string
  readonly senderPrivateB64: string
  readonly senderPublicB64: string
  readonly sessionAuthKeyB64: string
  readonly clientHelloB64: string
  readonly serverHelloFrameB64: string
  readonly transcriptHashB64: string
  readonly protocolSessionIdB64: string
  readonly receiverToSenderKeyB64: string
  readonly senderToReceiverKeyB64: string
  readonly rootPreloadPlaintextB64: string
}

const b64 = (value: string): Uint8Array<ArrayBuffer> =>
  Uint8Array.from(Buffer.from(value, 'base64'))

const vectorUrl = (name: string): URL =>
  new URL(`../../../core/testvectors/${name}`, import.meta.url)

const identity = loadVectorFile(vectorUrl('v2-identity.json')).cases[0] as unknown as IdentityVector
const descriptorVector = loadVectorFile(vectorUrl('v2-descriptor-object.json')).cases[0] as unknown as DescriptorVector
const preloadVector = loadVectorFile(vectorUrl('v2-session.json')).cases.find(
  (entry) => entry.name === 'sender-authenticated-x25519-transcript-with-root-preload',
) as unknown as RootPreloadVector

const ED25519_PKCS8_PREFIX = Buffer.from('302e020100300506032b657004220420', 'hex')
const X25519_PKCS8_PREFIX = Buffer.from('302e020100300506032b656e04220420', 'hex')
const X25519_SPKI_PREFIX = Buffer.from('302a300506032b656e032100', 'hex')

const signingKey = createPrivateKey({
  key: Buffer.concat([ED25519_PKCS8_PREFIX, Buffer.from(identity.senderSeedB64, 'base64')]),
  format: 'der',
  type: 'pkcs8',
})
const senderX25519Private = createPrivateKey({
  key: Buffer.concat([X25519_PKCS8_PREFIX, Buffer.from(preloadVector.senderPrivateB64, 'base64')]),
  format: 'der',
  type: 'pkcs8',
})
const senderX25519Public = b64(preloadVector.senderPublicB64)

function sealServerHelloFrame(
  clientHello: Uint8Array,
  shareInstance: Uint8Array,
  sessionAuthKey: Uint8Array,
  preloadPlaintext?: Uint8Array,
  options: {
    readonly wireVersion?: number
    readonly initialLaneId?: number
    readonly declaredPreloadLength?: number
    readonly tamperCiphertext?: boolean
  } = {},
): Uint8Array<ArrayBuffer> {
  const wireVersion = options.wireVersion ?? SESSION_WIRE_VERSION
  const declaredLen =
    options.declaredPreloadLength ??
    (preloadPlaintext === undefined ? 0 : preloadPlaintext.byteLength + 16)
  const body = new Uint8Array(113)
  body.set(Buffer.from('WS2S'), 0)
  body[4] = wireVersion
  body.set(createHash('sha256').update(clientHello).digest(), 5)
  body.fill(0x71, 37, 69)
  body.set(senderX25519Public, 69)
  const view = new DataView(body.buffer)
  view.setUint32(101, options.initialLaneId ?? 1, false)
  view.setUint32(105, 0, false)
  view.setUint32(109, declaredLen, false)
  const preimage = Buffer.concat([
    Buffer.from('windshare/v2 server-hello\0'),
    createHash('sha256').update(body).digest(),
  ])
  const signature = sign(null, preimage, signingKey)
  const header = Uint8Array.from(Buffer.concat([body, signature]))
  if (preloadPlaintext === undefined) return header

  const receiverPublic = clientHello.subarray(70, 102)
  const shared = diffieHellman({
    privateKey: senderX25519Private,
    publicKey: createPublicKey({
      key: Buffer.concat([X25519_SPKI_PREFIX, Buffer.from(receiverPublic)]),
      format: 'der',
      type: 'spki',
    }),
  })
  const transcriptHash = createHash('sha256')
    .update(Buffer.concat([clientHello, header]))
    .digest()
  const protocolSessionId = createHash('sha256')
    .update(Buffer.concat([Buffer.from('windshare/v2 protocol-session\0'), transcriptHash]))
    .digest()
    .subarray(0, 16)
  const handshakeSecret = Buffer.from(
    hkdfSync(
      'sha256',
      shared,
      sessionAuthKey,
      Buffer.concat([Buffer.from('windshare/v2 handshake\0'), transcriptHash]),
      32,
    ),
  )
  const rootKey = Buffer.from(
    hkdfSync(
      'sha256',
      handshakeSecret,
      new Uint8Array(0),
      Buffer.concat([Buffer.from('windshare/v2 handshake/root-catalog\0'), transcriptHash]),
      32,
    ),
  )
  const ctLenBytes = Buffer.alloc(4)
  ctLenBytes.writeUInt32BE(preloadPlaintext.byteLength + 16, 0)
  const aad = Buffer.concat([
    Buffer.from('windshare/v2 handshake/root-catalog\0'),
    Buffer.of(wireVersion),
    shareInstance,
    protocolSessionId,
    ctLenBytes,
  ])
  const cipher = createCipheriv('aes-256-gcm', rootKey, new Uint8Array(12))
  cipher.setAAD(aad)
  const encrypted = Buffer.concat([cipher.update(preloadPlaintext), cipher.final(), cipher.getAuthTag()])
  if (options.tamperCiphertext) encrypted[encrypted.byteLength - 1]! ^= 0x01
  return Uint8Array.from(Buffer.concat([header, encrypted]))
}

async function openFixtureDescriptor(): Promise<{
  readonly descriptor: ShareDescriptor
  readonly readSecret: Uint8Array<ArrayBuffer>
}> {
  const readSecret = b64(identity.readSecretB64)
  const descriptor = await openShareDescriptor(b64(descriptorVector.objectB64), {
    suite: 2,
    readSecret,
    pkHash: b64(identity.pkHashB64),
    shareIdRaw: b64(identity.shareIdRawB64),
    shareId: identity.shareId,
  })
  return { descriptor, readSecret }
}

class OneShotHandshakeChannel implements FrameChannel {
  readonly frames: ReadableStream<Uint8Array<ArrayBuffer>>
  readonly availability = new AbortController()
  state: 'open' | 'closed' = 'open'
  #controller!: ReadableStreamDefaultController<Uint8Array<ArrayBuffer>>
  readonly #buildReply: (clientHello: Uint8Array) => Uint8Array<ArrayBuffer>

  get unavailable(): AbortSignal {
    return this.availability.signal
  }

  constructor(buildReply: (clientHello: Uint8Array) => Uint8Array<ArrayBuffer>) {
    this.#buildReply = buildReply
    this.frames = new ReadableStream({
      start: (controller) => {
        this.#controller = controller
      },
    })
  }

  async send(frame: Uint8Array): Promise<void> {
    this.#controller.enqueue(this.#buildReply(frame))
  }

  async sendTerminal(frame: Uint8Array): Promise<void> {
    await this.send(frame)
  }

  async close(): Promise<void> {
    this.state = 'closed'
    this.availability.abort(new Error('closed'))
    try {
      this.#controller.close()
    } catch {
      // Reader already cancelled.
    }
  }
}

function decodeRootPreload(descriptor: ShareDescriptor): ReceiverRootPreload<CatalogPage> {
  return {
    mode: 'request',
    decode: async (payload, signal) => {
      try {
        return {
          status: 'admitted',
          value: await decodePreloadedRootPage(descriptor, payload, signal),
        }
      } catch (error) {
        if (error instanceof ProtocolViolationError) {
          return { status: 'invalid', cause: error }
        }
        throw error
      }
    },
  }
}

describe('handshake synthetic-root preload', () => {
  it('authenticates ServerHello root preload purely during handshake and seeds CatalogClient without LIST_CHILDREN', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const rootPreloadCbor = b64(preloadVector.rootPreloadPlaintextB64)
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)
    const store = new MemoryCatalogPageStore()
    let stageCalls = 0
    const originalBegin = store.begin.bind(store)
    vi.spyOn(store, 'begin').mockImplementation((directoryIdText) => {
      const staging = originalBegin(directoryIdText)
      return {
        ...staging,
        stage: (page) => {
          stageCalls += 1
          staging.stage(page)
        },
      }
    })
    let observedPayload: Uint8Array | undefined

    const channel = new OneShotHandshakeChannel((clientHello) => {
      expect(clientHello.byteLength).toBe(CLIENT_HELLO_BYTES)
      expect(clientHello[5]).toBe(CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD)
      return sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor)
    })
    const { session: runtime, preloadedRoot: decodedPage } = await ReceiverSessionRuntime.connect({
      descriptor,
      readSecret,
      initialChannel: channel,
      rootPreload: {
        mode: 'request',
        decode: async (payload, signal) => {
          observedPayload = payload
          return {
            status: 'admitted',
            value: await decodePreloadedRootPage(descriptor, payload, signal),
          }
        },
      },
    })
    try {
      expect('preloadedRootCatalog' in runtime.keys).toBe(false)
      expect('takePreloadedRootPage' in runtime).toBe(false)
      // Raw decrypted preload bytes are wiped immediately after admission,
      // while local catalog storage remains untouched until post-handshake seeding.
      expect(observedPayload).toBeDefined()
      expect(observedPayload!.every((byte) => byte === 0)).toBe(true)
      expect(stageCalls).toBe(0)
      expect(decodedPage).toBeDefined()

      const seeded = seedPreloadedRootPage(store, descriptor, decodedPage!)
      expect(stageCalls).toBe(1)

      const fetchPage = vi.fn(async () => {
        throw new Error('synthetic root should be served without LIST_CHILDREN')
      })
      const catalog = new CatalogClient({
        descriptor,
        operations: { fetchPage },
        store,
      })
      const browseSession = catalog.createBrowseSession()
      try {
        // Re-seeding the exact committed root is idempotent; conflicting state still fails as local-storage.
        expect(seedPreloadedRootPage(store, descriptor, decodedPage!)).toEqual(seeded)
        expect(stageCalls).toBe(1)
        const conflictingCommitment = decodedPage!.objectCommitment.slice()
        conflictingCommitment[0] = (conflictingCommitment[0] ?? 0) ^ 0xff
        expect(() =>
          seedPreloadedRootPage(store, descriptor, {
            ...decodedPage!,
            objectCommitment: conflictingCommitment,
          }),
        ).toThrowError(expect.objectContaining({ name: 'CatalogPageStoreError', kind: 'local-storage' }))
        expect(browseSession.peekCachedPage(descriptor.syntheticRoot, 0)?.entries.map((entry) => entry.name))
          .toEqual(['photos', 'readme.txt'])
        const committed = await catalog.loadDirectory(descriptor.syntheticRoot)
        const page0 = await catalog.page(committed, 0)
        expect(page0.entries.map((entry) => entry.name)).toEqual(['photos', 'readme.txt'])
        expect(fetchPage).not.toHaveBeenCalled()
      } finally {
        browseSession.cancel()
        catalog.close()
      }
    } finally {
      await runtime.close()
    }
  })

  it('omits root-preload flag by default and rejects unsolicited preloads', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const rootPreloadCbor = b64(preloadVector.rootPreloadPlaintextB64)
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)

    const hs = await createReceiverHandshake({ descriptor, readSecret })
    expect(hs.clientHello.byteLength).toBe(CLIENT_HELLO_BYTES)
    expect(hs.clientHello[5]).toBe(0)
    const unsolicited = sealServerHelloFrame(
      hs.clientHello,
      descriptor.shareInstance,
      sessionAuthKey,
      rootPreloadCbor,
    )
    let caught: unknown
    try {
      await hs.acceptServerHello(unsolicited)
    } catch (error) {
      caught = error
    }
    expect(caught).toBeInstanceOf(TranscriptError)
    const transcriptError = caught as TranscriptError
    expect(transcriptError.message).toMatch(/unsolicited/i)
    expect(transcriptError.code).toBe('unsolicited_root_preload')
    expect(transcriptError.ciphertextBytes).toBe(rootPreloadCbor.byteLength + 16)
    expect(transcriptError.sessionIdentity).toMatchObject({ initialLaneId: 1, initialLaneEpoch: 0 })
    expect(transcriptError.sessionIdentity?.protocolSessionId.byteLength).toBe(16)
  })

  it('rejects tampered ciphertext, legacy v3 frames, and invalid preload lengths in acceptServerHello', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const rootPreloadCbor = b64(preloadVector.rootPreloadPlaintextB64)
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)

    // Tampered ciphertext fails closed with TranscriptError carrying the
    // authenticated handshake identity for sender/receiver trace correlation.
    {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: true })
      const frame = sealServerHelloFrame(
        hs.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        rootPreloadCbor,
        { tamperCiphertext: true },
      )
      const expectedTranscriptHash = createHash('sha256')
        .update(Buffer.concat([hs.clientHello, frame.subarray(0, SERVER_HELLO_HEADER_BYTES)]))
        .digest()
      const expectedSessionId = Uint8Array.from(
        createHash('sha256')
          .update(Buffer.concat([Buffer.from('windshare/v2 protocol-session\0'), expectedTranscriptHash]))
          .digest()
          .subarray(0, 16),
      )
      let caught: unknown
      try {
        await hs.acceptServerHello(frame)
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(TranscriptError)
      const transcriptError = caught as TranscriptError
      expect(transcriptError.code).toBe('root_preload_auth_failed')
      expect(transcriptError.ciphertextBytes).toBe(rootPreloadCbor.byteLength + 16)
      expect(transcriptError.sessionIdentity).toEqual({
        protocolSessionId: expectedSessionId,
        initialLaneId: 1,
        initialLaneEpoch: 0,
      })
    }

    // Mismatched ClientHello binding must fail before preload checks so stale or
    // wrong-session frames are never misclassified as unsolicited/invalid preload.
    {
      const other = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: true })
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: false })
      const wrongSessionFrame = sealServerHelloFrame(
        other.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        rootPreloadCbor,
      )
      other.discard()
      let caught: unknown
      try {
        await hs.acceptServerHello(wrongSessionFrame)
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(TranscriptError)
      expect((caught as TranscriptError).message).toMatch(/another ClientHello/i)
      expect((caught as TranscriptError).code).toBeUndefined()
    }

    // Truncated unsolicited preload must report invalid_root_preload_length
    // before unsolicited_root_preload while preserving authenticated correlation.
    {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: false })
      const truncatedUnsolicited = sealServerHelloFrame(
        hs.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        rootPreloadCbor,
      ).subarray(0, SERVER_HELLO_HEADER_BYTES)
      let caught: unknown
      try {
        await hs.acceptServerHello(truncatedUnsolicited)
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(TranscriptError)
      const transcriptError = caught as TranscriptError
      expect(transcriptError.code).toBe('invalid_root_preload_length')
      expect(transcriptError.ciphertextBytes).toBeUndefined()
      expect(transcriptError.sessionIdentity).toMatchObject({ initialLaneId: 1, initialLaneEpoch: 0 })
      expect(transcriptError.sessionIdentity?.protocolSessionId.byteLength).toBe(16)
    }

    // Tampering rootPreloadLength before signature verification (with or without
    // matching garbage bytes) must report invalid sender signature, not preload errors.
    for (const appendGarbage of [true, false]) {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: false })
      const cleanHeader = sealServerHelloFrame(hs.clientHello, descriptor.shareInstance, sessionAuthKey)
      const mutated = appendGarbage
        ? Uint8Array.from(Buffer.concat([cleanHeader, Buffer.alloc(32)]))
        : cleanHeader.slice()
      new DataView(mutated.buffer, mutated.byteOffset, mutated.byteLength).setUint32(109, 32, false)
      let caught: unknown
      try {
        await hs.acceptServerHello(mutated)
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(TranscriptError)
      expect((caught as TranscriptError).message).toMatch(/sender signature is invalid/i)
      expect((caught as TranscriptError).code).toBeUndefined()
    }

    // Signed zero lane identity must fail before preload classification.
    {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: false })
      const badLane = sealServerHelloFrame(
        hs.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        rootPreloadCbor,
        { initialLaneId: 0 },
      )
      let caught: unknown
      try {
        await hs.acceptServerHello(badLane)
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(TranscriptError)
      expect((caught as TranscriptError).message).toMatch(/initial lane identity is invalid/i)
      expect((caught as TranscriptError).code).toBeUndefined()
    }

    // Legacy v3 173-byte frame reports unsupported wire version.
    {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: true })
      const legacyV3 = new Uint8Array(173)
      legacyV3.set(Buffer.from('WS2S'), 0)
      legacyV3[4] = 3
      await expect(hs.acceptServerHello(legacyV3)).rejects.toThrow(
        /wire version is unsupported/i,
      )
    }

    // Impossible declared lengths (1..16 or > max) fail closed.
    for (const invalidLen of [1, 16, MAX_HANDSHAKE_ROOT_PRELOAD_BYTES + 17]) {
      const hs = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: true })
      const header = sealServerHelloFrame(
        hs.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        undefined,
        { declaredPreloadLength: invalidLen },
      )
      const padded = new Uint8Array(SERVER_HELLO_HEADER_BYTES + invalidLen)
      padded.set(header, 0)
      await expect(hs.acceptServerHello(padded)).rejects.toThrow(TranscriptError)
    }
  })
})

describe('handshake synthetic-root preload admission failures', () => {
  it('fails closed during ReceiverSessionRuntime.connect on hostile preloaded root CBOR payloads', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)
    const generation = new Uint8Array(16).fill(0x88)
    const folderId = new Uint8Array(16).fill(0x66)
    const secondFileId = new Uint8Array(16).fill(0x77)

    const encodeMap = (entries: ReadonlyArray<readonly [number, unknown]>): Uint8Array =>
      Uint8Array.from(encode(new Map<number, unknown>(entries), rfc8949EncodeOptions))

    const wrongDirCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, folderId],
      [3, generation],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [7, []],
      [8, 0],
    ])
    const multiPageCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, generation],
      [4, 0],
      [5, 2],
      [6, new Uint8Array(32)],
      [7, [[1, folderId, 'photos', null, 1700000100, 0, 1]]],
      [8, 0],
    ])
    const selfRefCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, generation],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [7, [[1, descriptor.syntheticRoot, 'loop', null, 1700000100, 0, 1]]],
      [8, 0],
    ])
    const outOfOrderCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, generation],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [
        7,
        [
          [2, folderId, 'z.txt', 10, 1700000100, 0, 1],
          [2, secondFileId, 'a.txt', 10, 1700000100, 0, 1],
        ],
      ],
      [8, 0],
    ])
    const duplicateNodeIdCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, generation],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [
        7,
        [
          [2, folderId, 'a.txt', 10, 1700000100, 0, 1],
          [2, folderId, 'b.txt', 10, 1700000100, 0, 1],
        ],
      ],
      [8, 0],
    ])
    const collidingSiblingNameCbor = encodeMap([
      [0, 1],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, generation],
      [4, 0],
      [5, 1],
      [6, new Uint8Array(32)],
      [
        7,
        [
          [2, folderId, 'Readme.txt', 10, 1700000100, 0, 1],
          [2, secondFileId, 'readme.txt', 10, 1700000100, 0, 1],
        ],
      ],
      [8, 0],
    ])
    const directoryFailureCbor = encodeMap([
      [0, 2],
      [1, descriptor.shareInstance],
      [2, descriptor.syntheticRoot],
      [3, new Uint8Array(16).fill(0xaa)],
      [4, 0x2002],
      [5, false],
      [6, null],
    ])

    const hostileCases = [
      { payload: new Uint8Array([0xff, 0x00]), causeType: CborError },
      { payload: wrongDirCbor, causeType: CborError },
      { payload: multiPageCbor, causeType: CatalogProtocolError },
      { payload: selfRefCbor, causeType: CatalogProtocolError },
      { payload: outOfOrderCbor, causeType: CatalogProtocolError },
      { payload: duplicateNodeIdCbor, causeType: CatalogProtocolError },
      { payload: collidingSiblingNameCbor, causeType: CatalogProtocolError },
      { payload: directoryFailureCbor, causeType: CatalogProtocolError },
    ] as const

    for (const hostile of hostileCases) {
      const events: ProtocolTraceEvent[] = []
      let observedPayload: Uint8Array | undefined
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, hostile.payload),
      )
      const error = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        protocolTrace: { current: (event) => { events.push(event) } },
        rootPreload: {
          mode: 'request',
          decode: async (payload, signal) => {
            observedPayload = payload
            try {
              return {
                status: 'admitted',
                value: await decodePreloadedRootPage(descriptor, payload, signal),
              }
            } catch (cause) {
              if (cause instanceof ProtocolViolationError) {
                return { status: 'invalid', cause }
              }
              throw cause
            }
          },
        },
      }).then(
        () => undefined,
        (cause: unknown) => cause,
      )
      expect(error).toBeInstanceOf(TranscriptError)
      const transcriptError = error as TranscriptError
      expect(transcriptError.code).toBe('root_preload_catalog_invalid')
      expect(transcriptError.ciphertextBytes).toBe(hostile.payload.byteLength + 16)
      expect(transcriptError.sessionIdentity).toMatchObject({ initialLaneId: 1, initialLaneEpoch: 0 })
      expect(transcriptError.cause).toBeInstanceOf(ProtocolViolationError)
      expect(transcriptError.cause).toBeInstanceOf(hostile.causeType)
      if (hostile.causeType === CatalogProtocolError) {
        expect(transcriptError.cause).not.toBeInstanceOf(CborError)
      }
      // Every hostile preload violation must fail closed immediately in recovery.
      expect(isTerminalRecoveryFailure(error)).toBe(true)
      expect(channel.state).toBe('closed')
      expect(observedPayload?.every((byte) => byte === 0)).toBe(true)
      const projected = projectProtocolTraceEvent(
        events.find((event) => event.eventName === 'handshake_root_preload')!,
      )
      expect(projected.payload).toMatchObject({
        role: 'receiver',
        requested: true,
        outcome: 'rejected',
        failure_reason: 'catalog_invalid',
      })
    }
  })

  it('keeps local catalog budget failures outside handshake diagnostics and wipes plaintext on cancel', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const rootPreloadCbor = b64(preloadVector.rootPreloadPlaintextB64)
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)

    // A valid preload is admitted cleanly during handshake; constrained local store
    // seeding happens afterward without emitting a bogus catalog_invalid trace.
    {
      const events: ProtocolTraceEvent[] = []
      const tinyStore = new MemoryCatalogPageStore({ maxEntries: 1, maxMetadataBytes: 1024 })
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      const { session: runtime, preloadedRoot: decodedPage } = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        protocolTrace: { current: (event) => { events.push(event) } },
        rootPreload: decodeRootPreload(descriptor),
      })
      try {
        const projected = projectProtocolTraceEvent(
          events.find((event) => event.eventName === 'handshake_root_preload')!,
        )
        expect(projected.payload).toMatchObject({
          role: 'receiver',
          requested: true,
          outcome: 'admitted',
          ciphertext_bytes: String(rootPreloadCbor.byteLength + 16),
        })
        expect(() =>
          seedPreloadedRootPage(tinyStore, descriptor, decodedPage!),
        ).toThrowError(expect.objectContaining({ name: 'CatalogPageStoreError', kind: 'resource-limit' }))
        expect(tinyStore.loadDirectory(descriptor.syntheticRootId)).toBeUndefined()
        expect(
          events.filter((event) => event.eventName === 'handshake_root_preload'),
        ).toHaveLength(1)
      } finally {
        tinyStore.close()
        await runtime.close()
      }
    }

    // Cancellation during decode omits handshake_root_preload rejection traces and wipes raw plaintext.
    {
      const events: ProtocolTraceEvent[] = []
      const abortController = new AbortController()
      let observedPayload: Uint8Array | undefined
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      await expect(
        ReceiverSessionRuntime.connect({
          descriptor,
          readSecret,
          initialChannel: channel,
          signal: abortController.signal,
          protocolTrace: { current: (event) => { events.push(event) } },
          rootPreload: {
            mode: 'request',
            decode: async (payload, signal) => {
              observedPayload = payload
              abortController.abort(new DOMException('cancelled', 'AbortError'))
              signal.throwIfAborted()
              return { status: 'admitted', value: undefined }
            },
          },
        }),
      ).rejects.toMatchObject({ name: 'AbortError' })
      expect(channel.state).toBe('closed')
      expect(observedPayload?.every((byte) => byte === 0)).toBe(true)
      expect(events.filter((event) => event.eventName === 'handshake_root_preload')).toHaveLength(0)
    }

    // Explicit invalid decode results fail closed with TranscriptError and emit
    // catalog_invalid regardless of the caller's internal domain error class.
    {
      const events: ProtocolTraceEvent[] = []
      const domainFailure = new CatalogClientError('custom domain catalog rejection')
      let observedPayload: Uint8Array | undefined
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      const caught = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        protocolTrace: { current: (event) => { events.push(event) } },
        rootPreload: {
          mode: 'request',
          decode: async (payload) => {
            observedPayload = payload
            return { status: 'invalid', cause: domainFailure }
          },
        },
      }).then(
        () => undefined,
        (cause: unknown) => cause,
      )
      expect(caught).toBeInstanceOf(TranscriptError)
      expect((caught as TranscriptError).code).toBe('root_preload_catalog_invalid')
      expect((caught as TranscriptError).cause).toBe(domainFailure)
      expect((caught as TranscriptError).message).toBe(domainFailure.message)
      expect(isTerminalRecoveryFailure(caught)).toBe(true)
      expect(channel.state).toBe('closed')
      expect(observedPayload?.every((byte) => byte === 0)).toBe(true)
      const projected = projectProtocolTraceEvent(
        events.find((event) => event.eventName === 'handshake_root_preload')!,
      )
      expect(projected.payload).toMatchObject({
        role: 'receiver',
        requested: true,
        outcome: 'rejected',
        failure_reason: 'catalog_invalid',
      })
    }

    // Unexpected local callback exceptions propagate directly without fabricating
    // a remote catalog_invalid protocol violation trace.
    {
      const events: ProtocolTraceEvent[] = []
      const localFailure = new TypeError('local preload decoder bug')
      let observedPayload: Uint8Array | undefined
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      await expect(
        ReceiverSessionRuntime.connect({
          descriptor,
          readSecret,
          initialChannel: channel,
          protocolTrace: { current: (event) => { events.push(event) } },
          rootPreload: {
            mode: 'request',
            decode: async (payload) => {
              observedPayload = payload
              throw localFailure
            },
          },
        }),
      ).rejects.toBe(localFailure)
      expect(channel.state).toBe('closed')
      expect(observedPayload?.every((byte) => byte === 0)).toBe(true)
      expect(events.filter((event) => event.eventName === 'handshake_root_preload')).toHaveLength(0)
    }
  })
})

describe('handshake root preload protocol trace', () => {
  it('emits structured handshake_root_preload traces across admitted, omitted, and rejected outcomes', async () => {
    const { descriptor, readSecret } = await openFixtureDescriptor()
    const rootPreloadCbor = b64(preloadVector.rootPreloadPlaintextB64)
    const sessionAuthKey = b64(preloadVector.sessionAuthKeyB64)
    const wantCiphertextBytes = rootPreloadCbor.byteLength + 16
    const collectTrace = (): {
      readonly events: ProtocolTraceEvent[]
      readonly source: ProtocolTraceSource
    } => {
      const events: ProtocolTraceEvent[] = []
      return { events, source: { current: (event) => { events.push(event) } } }
    }

    // Admitted: emitted only after pure preload verification, before initial lane attach, with no filenames.
    {
      const events: ProtocolTraceEvent[] = []
      const order: string[] = []
      const traceSource: ProtocolTraceSource = {
        current: (event) => {
          events.push(event)
          order.push(event.eventName)
        },
      }
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      const { session: runtime, preloadedRoot } = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        rootPreload: {
          mode: 'request',
          decode: async (payload, signal) => {
            const page = await decodePreloadedRootPage(descriptor, payload, signal)
            order.push('preload_decoded')
            return { status: 'admitted', value: page }
          },
        },
        protocolTrace: traceSource,
      })
      expect(preloadedRoot?.entries.length).toBeGreaterThan(0)
      await runtime.close()

      expect(order.slice(0, 3)).toEqual([
        'preload_decoded',
        'handshake_root_preload',
        'lane_transition',
      ])
      const projected = projectProtocolTraceEvent(events[0]!)
      expect(projected.event).toBe('handshake_root_preload')
      expect(projected.correlation).toMatchObject({ lane_id: 1, lane_epoch: 0 })
      expect(typeof projected.correlation?.protocol_session_id).toBe('string')
      expect(projected.correlation?.protocol_operation_id).toBeUndefined()
      expect(projected.payload).toMatchObject({
        role: 'receiver',
        requested: true,
        outcome: 'admitted',
        ciphertext_bytes: String(wantCiphertextBytes),
      })
      expect(typeof projected.payload?.handshake_rtt_ms).toBe('number')
      expect(JSON.stringify(projected)).not.toContain('demo.txt')
    }

    // A decoder that legitimately resolves to undefined must still emit admitted, not omitted.
    {
      const { events, source } = collectTrace()
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      const { session: runtime, preloadedRoot } = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        rootPreload: {
          mode: 'request',
          decode: async () => ({ status: 'admitted', value: undefined }),
        },
        protocolTrace: source,
      })
      expect(preloadedRoot).toBeUndefined()
      await runtime.close()
      const preloadEvents = events.filter((e) => e.eventName === 'handshake_root_preload')
      expect(preloadEvents).toHaveLength(1)
      expect(projectProtocolTraceEvent(preloadEvents[0]!).payload).toMatchObject({
        role: 'receiver',
        requested: true,
        outcome: 'admitted',
        ciphertext_bytes: String(wantCiphertextBytes),
      })
    }

    // Omitted: opt-out vs sender-omitted are distinct.
    for (const tc of [
      { requested: false, rootPreload: { mode: 'omit' } as ReceiverRootPreload, wantReason: 'not_requested' },
      {
        requested: true,
        rootPreload: {
          mode: 'request',
          decode: async () => ({ status: 'admitted', value: undefined }),
        } as ReceiverRootPreload,
        wantReason: 'sender_omitted',
      },
    ] as const) {
      const { events, source } = collectTrace()
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey),
      )
      const { session: runtime, preloadedRoot } = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        rootPreload: tc.rootPreload,
        protocolTrace: source,
      })
      expect(preloadedRoot).toBeUndefined()
      await runtime.close()
      const preloadEvents = events.filter((e) => e.eventName === 'handshake_root_preload')
      expect(preloadEvents).toHaveLength(1)
      const projected = projectProtocolTraceEvent(preloadEvents[0]!)
      expect(projected.payload).toMatchObject({
        role: 'receiver',
        requested: tc.requested,
        outcome: 'omitted',
        omission_reason: tc.wantReason,
      })
      expect(projected.payload?.ciphertext_bytes).toBeUndefined()
      expect(typeof projected.correlation?.protocol_session_id).toBe('string')
    }

    // Rejected: all handshake_root_preload rejections happen after signature and
    // lane verification, so every failure carries authenticated session correlation.
    const deriveExpectedSessionId = (clientHello: Uint8Array, frame: Uint8Array): string => {
      const transcriptHash = createHash('sha256')
        .update(Buffer.concat([clientHello, frame.subarray(0, SERVER_HELLO_HEADER_BYTES)]))
        .digest()
      const sessionId = createHash('sha256')
        .update(Buffer.concat([Buffer.from('windshare/v2 protocol-session\0'), transcriptHash]))
        .digest()
        .subarray(0, 16)
      return encodeBase64Url(Uint8Array.from(sessionId))
    }
    const rejectedCases = [
      {
        name: 'unsolicited',
        requested: false,
        rootPreload: () => ({ mode: 'omit' }) as ReceiverRootPreload,
        frame: (ch: Uint8Array) =>
          sealServerHelloFrame(ch, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
        wantError: TranscriptError,
        wantReason: 'unsolicited',
        wantCiphertextBytes: String(wantCiphertextBytes),
      },
      {
        name: 'invalid_length',
        requested: true,
        rootPreload: () => ({
          mode: 'request',
          decode: async () => ({ status: 'admitted', value: undefined }),
        }) as ReceiverRootPreload,
        frame: (ch: Uint8Array) =>
          sealServerHelloFrame(ch, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor).subarray(
            0,
            SERVER_HELLO_HEADER_BYTES,
          ),
        wantError: TranscriptError,
        wantReason: 'invalid_length',
        wantCiphertextBytes: undefined,
      },
      {
        name: 'auth_failed',
        requested: true,
        rootPreload: () => ({
          mode: 'request',
          decode: async () => ({ status: 'admitted', value: undefined }),
        }) as ReceiverRootPreload,
        frame: (ch: Uint8Array) =>
          sealServerHelloFrame(ch, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor, {
            tamperCiphertext: true,
          }),
        wantError: TranscriptError,
        wantReason: 'auth_failed',
        wantCiphertextBytes: String(wantCiphertextBytes),
      },
      {
        name: 'catalog_invalid',
        requested: true,
        rootPreload: () => decodeRootPreload(descriptor),
        frame: (ch: Uint8Array) =>
          sealServerHelloFrame(ch, descriptor.shareInstance, sessionAuthKey, new Uint8Array([0xff, 0x00])),
        wantError: TranscriptError,
        wantReason: 'catalog_invalid',
        wantCiphertextBytes: String(2 + 16),
      },
    ] as const

    for (const tc of rejectedCases) {
      const { events, source } = collectTrace()
      let expectedSessionId: string | undefined
      const channel = new OneShotHandshakeChannel((clientHello) => {
        const frame = tc.frame(clientHello)
        expectedSessionId = deriveExpectedSessionId(clientHello, frame)
        return frame
      })
      await expect(
        ReceiverSessionRuntime.connect({
          descriptor,
          readSecret,
          initialChannel: channel,
          rootPreload: tc.rootPreload(),
          protocolTrace: source,
        }),
      ).rejects.toThrow(tc.wantError)
      const preloadEvents = events.filter((e) => e.eventName === 'handshake_root_preload')
      expect(preloadEvents).toHaveLength(1)
      const projected = projectProtocolTraceEvent(preloadEvents[0]!)
      expect(projected.payload).toMatchObject({
        role: 'receiver',
        requested: tc.requested,
        outcome: 'rejected',
        failure_reason: tc.wantReason,
      })
      expect(projected.payload?.ciphertext_bytes).toBe(tc.wantCiphertextBytes)
      expect(projected.correlation).toEqual({
        protocol_session_id: expectedSessionId,
        lane_id: 1,
        lane_epoch: 0,
      })
    }

    // Tampered rootPreloadLength headers must fail signature verification without
    // emitting any handshake_root_preload rejection trace.
    for (const tc of [
      { rootPreload: { mode: 'omit' } as ReceiverRootPreload, appendGarbage: true },
      {
        rootPreload: {
          mode: 'request',
          decode: async () => ({ status: 'admitted', value: undefined }),
        } as ReceiverRootPreload,
        appendGarbage: false,
      },
    ]) {
      const { events, source } = collectTrace()
      const channel = new OneShotHandshakeChannel((clientHello) => {
        const cleanHeader = sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey)
        const mutated = tc.appendGarbage
          ? Uint8Array.from(Buffer.concat([cleanHeader, Buffer.alloc(32)]))
          : cleanHeader.slice()
        new DataView(mutated.buffer, mutated.byteOffset, mutated.byteLength).setUint32(109, 32, false)
        return mutated
      })
      await expect(
        ReceiverSessionRuntime.connect({
          descriptor,
          readSecret,
          initialChannel: channel,
          rootPreload: tc.rootPreload,
          protocolTrace: source,
        }),
      ).rejects.toThrow(/sender signature is invalid/i)
      expect(events.filter((e) => e.eventName === 'handshake_root_preload')).toHaveLength(0)
    }

    // Wrong-ClientHello ServerHello carrying preload must not emit a preload rejection trace.
    {
      const { events, source } = collectTrace()
      const other = await createReceiverHandshake({ descriptor, readSecret, requestRootPreload: true })
      const wrongFrame = sealServerHelloFrame(
        other.clientHello,
        descriptor.shareInstance,
        sessionAuthKey,
        rootPreloadCbor,
      )
      other.discard()
      const channel = new OneShotHandshakeChannel(() => wrongFrame)
      await expect(
        ReceiverSessionRuntime.connect({
          descriptor,
          readSecret,
          initialChannel: channel,
          rootPreload: { mode: 'omit' },
          protocolTrace: source,
        }),
      ).rejects.toThrow(/another ClientHello/i)
      expect(events.filter((e) => e.eventName === 'handshake_root_preload')).toHaveLength(0)
    }

    // Throwing observer stays strictly passive and never breaks handshake admission.
    {
      const throwingTrace: ProtocolTraceSource = {
        current: () => { throw new Error('observer boom') },
      }
      const channel = new OneShotHandshakeChannel((clientHello) =>
        sealServerHelloFrame(clientHello, descriptor.shareInstance, sessionAuthKey, rootPreloadCbor),
      )
      const { session: runtime, preloadedRoot: decoded } = await ReceiverSessionRuntime.connect({
        descriptor,
        readSecret,
        initialChannel: channel,
        rootPreload: decodeRootPreload(descriptor),
        protocolTrace: throwingTrace,
      })
      expect(decoded?.entries.length).toBeGreaterThan(0)
      await runtime.close()
    }
  })
})
