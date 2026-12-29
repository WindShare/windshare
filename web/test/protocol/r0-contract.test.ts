import {
  createDecipheriv,
  diffieHellman,
  hkdfSync,
  verify,
} from 'node:crypto'

import { decode, encode, rfc8949EncodeOptions } from 'cborg'
import { describe, expect, it } from 'vitest'
import {
  CATALOG_DIRECTORY_ENTRIES,
  CATALOG_PAGE_ENTRIES,
  MAX_CATALOG_PAYLOAD_BYTES,
  MAXIMUM_CHUNK_BYTES,
  MINIMUM_CHUNK_BYTES,
} from '../../src/catalog/records'
import {
  FRAGMENT_INACTIVITY_TIMEOUT_MILLISECONDS,
  FRAGMENT_PAYLOAD_BYTES,
  LEASE_RENEW_AFTER_MILLISECONDS,
  LEASE_TTL_MILLISECONDS,
  MAXIMUM_OPEN_BATCH,
  MAXIMUM_REQUESTED_BLOCKS,
} from '../../src/content/flow'
import { MAX_FRAME_BYTES } from '../../src/contracts/channel'
import { DESCRIPTOR_OBJECT_BYTES } from '../../src/crypto/sender-object'
import { ENVELOPE_MAXIMUM_BYTES, EnvelopeOpener } from '../../src/session/envelope'
import { SESSION_WIRE_VERSION } from '../../src/session/version'
import { canonicalRelayDialEndpoint, canonicalRelayEndpoint, canonicalRelayIdentity } from '../../src/network/contracts/relay-endpoint'
import {
  RELAY_ERROR,
  RELAY_MAX_DESCRIPTOR_BYTES,
  RELAY_MAX_OPAQUE_CIPHERTEXT_BYTES,
} from '../../src/transport/relay/protocol'

import { loadVectorFile, type VectorCase } from '../vectors'
import {
  bytes,
  concat,
  derive,
  ed25519Public,
  expectCanonicalCBOR,
  expectSenderControl,
  expectDescriptorObject,
  fragmentDuplicateConflicts,
  hmacSha256,
  identity,
  namedCase,
  sha256,
  u32,
  u64,
  utf8,
  validSingleFragment,
  x25519Private,
  x25519Public,
} from './r0-contract-support'
import { CONTENT_PAYLOAD_NAMES, contentPayload, descriptorObjectVector } from './delivery-vectors'
import { semantics, type SemanticsVector } from './r0-semantics-fixture'

const AES_GCM_TAG_BYTES = 16
const OPERATION_HEADER_BYTES = 16
const OPERATION_NONCE_BYTES = 12
const FRAGMENT_HEADER_BYTES = 44

interface TranscriptVector extends VectorCase {
  readonly receiverPrivateB64: string
  readonly receiverPublicB64: string
  readonly senderPrivateB64: string
  readonly senderPublicB64: string
  readonly sessionAuthKeyB64: string
  readonly clientBodyB64: string
  readonly clientProofB64: string
  readonly clientHelloB64: string
  readonly serverBodyB64: string
  readonly serverSignatureB64: string
  readonly serverHelloB64: string
  readonly transcriptHashB64: string
  readonly protocolSessionIdB64: string
  readonly sharedSecretB64: string
  readonly handshakeSecretB64: string
  readonly receiverToSenderKeyB64: string
  readonly senderToReceiverKeyB64: string
  readonly initialLaneId: number
  readonly initialLaneEpoch: number
}

interface RootPreloadTranscriptVector extends VectorCase {
  readonly receiverPrivateB64: string
  readonly receiverPublicB64: string
  readonly senderPrivateB64: string
  readonly senderPublicB64: string
  readonly sessionAuthKeyB64: string
  readonly clientHelloB64: string
  readonly serverBodyB64: string
  readonly serverSignatureB64: string
  readonly serverHelloHeaderB64: string
  readonly serverHelloFrameB64: string
  readonly transcriptHashB64: string
  readonly protocolSessionIdB64: string
  readonly handshakeSecretB64: string
  readonly receiverToSenderKeyB64: string
  readonly senderToReceiverKeyB64: string
  readonly rootPreloadKeyB64: string
  readonly rootPreloadAadB64: string
  readonly rootPreloadPlaintextB64: string
  readonly rootPreloadCiphertextB64: string
  readonly initialLaneId: number
  readonly initialLaneEpoch: number
}

interface RegistrationVector extends VectorCase {
  readonly relayBaseUrl: string
  readonly dialEndpoint: string
  readonly relayIdentityEndpoint: string
  readonly descriptorDigestB64: string
  readonly resumeTokenB64: string
  readonly resumeTokenHashB64: string
  readonly relayIdentityB64: string
  readonly challengeIdB64: string
  readonly challengeNonceB64: string
  readonly expiresAt: string
  readonly preimageB64: string
  readonly signatureB64: string
  readonly registerInitB64: string
  readonly registerChallengeB64: string
  readonly registerProofB64: string
  readonly descriptorUploadB64: string
  readonly registeredB64: string
  readonly joinB64: string
  readonly relaySessionIdB64: string
  readonly descriptorDeliveryB64: string
  readonly resumeChallengeIdB64: string
  readonly resumeChallengeNonceB64: string
  readonly resumeExpiresAt: string
  readonly resumeInitB64: string
  readonly resumeChallengeB64: string
  readonly resumePreimageB64: string
  readonly resumeSignatureB64: string
  readonly resumeProofB64: string
  readonly resumeCredentialB64: string
  readonly stopIdB64: string
  readonly stopChallengeIdB64: string
  readonly stopChallengeNonceB64: string
  readonly stopExpiresAt: string
  readonly stopInitB64: string
  readonly stopChallengeB64: string
  readonly stopPreimageB64: string
  readonly stopSignatureB64: string
  readonly stopProofB64: string
  readonly stoppedB64: string
  readonly opaqueRelaySessionIdB64: string
  readonly opaqueCiphertextB64: string
  readonly opaqueRouteB64: string
  readonly stoppedErrorB64: string
}

interface RelayEndpointCase {
  readonly name: string
  readonly relayBaseUrl: string
  readonly accepted: boolean
  readonly dialEndpoint?: string
  readonly relayIdentityEndpoint?: string
  readonly relayIdentityB64?: string
}

interface RelayEndpointVector extends VectorCase {
  readonly cases: readonly RelayEndpointCase[]
}

interface TerminalVector extends VectorCase {
  readonly shareInstanceB64: string
  readonly protocolSessionIdB64: string
  readonly laneId: number
  readonly laneEpoch: number
  readonly sequence: string
  readonly trafficKeyB64: string
  readonly semanticBodyCborB64: string
  readonly plaintextB64: string
  readonly nonceB64: string
  readonly aadB64: string
  readonly envelopeB64: string
}

interface OperationErrorVector extends TerminalVector {
  readonly operationId: string
}

interface OpenResultsVector extends OperationErrorVector {
  readonly fileIdB64: string
  readonly revisionObjectB64: string
  readonly leaseIdB64: string
  readonly leaseTtlMilliseconds: string
  readonly renewAfterMilliseconds: string
}

interface LeaseResultVector extends OperationErrorVector {
  readonly leaseIdB64: string
  readonly leaseTtlMilliseconds: string
  readonly renewAfterMilliseconds: string
}

interface LaneAttachVector extends VectorCase {
  readonly shareInstanceB64: string
  readonly protocolSessionIdB64: string
  readonly grantLaneId: number
  readonly grantLaneEpoch: number
  readonly grantSequence: string
  readonly attachedLaneId: number
  readonly attachedLaneEpoch: number
  readonly grantOperationId: string
  readonly attachNonceB64: string
  readonly receiverToSenderKeyB64: string
  readonly senderToReceiverKeyB64: string
  readonly grantSemanticBodyCborB64: string
  readonly grantPlaintextB64: string
  readonly grantAadB64: string
  readonly grantEnvelopeB64: string
  readonly laneHelloBaseB64: string
  readonly laneHelloProofB64: string
  readonly laneHelloB64: string
  readonly laneAckBodyB64: string
  readonly laneAckSignatureB64: string
  readonly laneAckB64: string
  readonly laneRejectCode: number
  readonly laneRejectRetryAfterMilliseconds: number
  readonly laneRejectBodyB64: string
  readonly laneRejectSignatureB64: string
  readonly laneRejectB64: string
}

interface FragmentVector extends VectorCase {
  readonly operationId: string
  readonly recordIdB64: string
  readonly fragmentIndex: number
  readonly fragmentCount: number
  readonly totalLength: string
  readonly payloadLength: string
  readonly fragmentPlaintextB64: string
  readonly maxFrameBytes: number
  readonly maxOperationPlaintextBytes: number
  readonly maxFragmentPayloadBytes: number
  readonly maxBlockRecordBytes: number
  readonly fragmentTimeoutSeconds: number
  readonly mutationsRejected: readonly string[]
}

interface MaximumFragmentVector extends VectorCase {
  readonly operationId: string
  readonly recordPattern: string
  readonly recordLength: string
  readonly recordDigestB64: string
  readonly recordIdB64: string
  readonly fragmentCount: number
  readonly fragmentDigestsB64: readonly string[]
  readonly firstFragmentB64: string
  readonly lastFragmentB64: string
  readonly firstPayloadLength: string
  readonly lastPayloadLength: string
  readonly maxFrameBytes: number
  readonly maxOperationPlaintextBytes: number
  readonly maxFragmentPayloadBytes: number
  readonly maxBlockRecordBytes: number
}

const sessionCases = loadVectorFile(
  new URL('../../../core/testvectors/v2-session.json', import.meta.url),
).cases
const fragmentCases = loadVectorFile(
  new URL('../../../core/testvectors/v2-fragment.json', import.meta.url),
).cases
const fragment = namedCase<FragmentVector>(fragmentCases, 'single-fragment-block-record')
const maximumFragment = namedCase<MaximumFragmentVector>(
  fragmentCases,
  'maximum-block-record-fragmentation',
)
describe('R0 Go to TypeScript protocol contract', () => {
  it('derives suite-02 identities and every key from the capability', () => {
    const readSecret = bytes(identity.readSecretB64)
    const senderPublic = bytes(identity.senderPublicKeyB64)
    const shareInstance = bytes(identity.shareInstanceB64)
    const pkHash = sha256(concat(utf8('windshare/v2 sender-key\0'), senderPublic)).subarray(0, 16)
    const shareIdRaw = sha256(
      concat(utf8('windshare/v2 share-id\0'), pkHash),
    ).subarray(0, 12)
    expect(identity.suite).toBe(2)
    expect(readSecret).toHaveLength(16)
    expect(pkHash).toEqual(bytes(identity.pkHashB64))
    expect(shareIdRaw).toEqual(bytes(identity.shareIdRawB64))
    expect(
      sha256(concat(utf8('windshare/v2 share-id\0'), pkHash)).subarray(0, 12),
    ).toEqual(shareIdRaw)
    expect(Buffer.from(shareIdRaw).toString('base64url')).toBe(identity.shareId)
    expect(
      Buffer.from(concat(Uint8Array.of(identity.suite), readSecret, pkHash)).toString('base64url'),
    ).toBe(identity.keyString)
    expect(identity.keyString).toHaveLength(44)
    expect(derive(readSecret, 'windshare/v2 descriptor', pkHash)).toEqual(
      bytes(identity.descriptorKeyB64),
    )
    const transcript = namedCase<TranscriptVector>(sessionCases, 'sender-authenticated-x25519-transcript')
    expect(derive(readSecret, 'windshare/v2 session-auth', shareInstance)).toEqual(
      bytes(transcript.sessionAuthKeyB64),
    )
  })

  it('authenticates the bootstrap descriptor and checks canonical online content payloads', () => {
    const senderPublicKey = ed25519Public(bytes(identity.senderPublicKeyB64))
    expectDescriptorObject(senderPublicKey)
    for (const name of CONTENT_PAYLOAD_NAMES) {
      expectCanonicalCBOR(contentPayload(name))
    }
    const canonicalDescriptor = bytes(descriptorObjectVector.canonicalCborB64)
    expect((decode(canonicalDescriptor, { useMaps: true }) as Map<number, unknown>).get(6)).toBe(7)
    const nonMinimalFirstKey = concat(
      canonicalDescriptor.subarray(0, 1),
      Uint8Array.of(0x18, 0x00),
      canonicalDescriptor.subarray(2),
    )
    expect(() => expectCanonicalCBOR(nonMinimalFirstKey)).toThrow()

  })

})

it('opens the authenticated Go session envelope with the runtime codec', async () => {
  const vector = namedCase<OpenResultsVector>(sessionCases, 'relative-lease-open-results')
  const opener = new EnvelopeOpener(bytes(vector.trafficKeyB64), {
    shareInstance: bytes(vector.shareInstanceB64),
    protocolSessionId: bytes(vector.protocolSessionIdB64),
    laneId: vector.laneId,
    laneEpoch: vector.laneEpoch,
    direction: 1,
  })
  const frame = bytes(vector.envelopeB64)
  const oldVersion = frame.slice()
  oldVersion[0] = 2
  await expect(opener.open(oldVersion)).rejects.toThrow(/header/i)
  await expect(opener.open(frame)).resolves.toEqual({
    sequence: 0n, plaintext: bytes(vector.plaintextB64),
  })
})

it('binds encrypted synthetic-root preload in ServerHello', () => {
  const preload = namedCase<RootPreloadTranscriptVector>(
    sessionCases,
    'sender-authenticated-x25519-transcript-with-root-preload',
  )
  const senderPublicKey = ed25519Public(bytes(identity.senderPublicKeyB64))
  const preloadClientHello = bytes(preload.clientHelloB64)
  expect(preloadClientHello).toHaveLength(134)
  expect(preloadClientHello[5]).toBe(1)
  const header = concat(bytes(preload.serverBodyB64), bytes(preload.serverSignatureB64))
  expect(header).toEqual(bytes(preload.serverHelloHeaderB64))
  expect(
    verify(
      null,
      concat(utf8('windshare/v2 server-hello\0'), sha256(bytes(preload.serverBodyB64))),
      senderPublicKey,
      bytes(preload.serverSignatureB64),
    ),
  ).toBe(true)
  const transcriptHash = sha256(concat(bytes(preload.clientHelloB64), header))
  const protocolSessionId = sha256(
    concat(utf8('windshare/v2 protocol-session\0'), transcriptHash),
  ).subarray(0, 16)
  const shared = Uint8Array.from(
    diffieHellman({
      privateKey: x25519Private(bytes(preload.receiverPrivateB64)),
      publicKey: x25519Public(bytes(preload.senderPublicB64)),
    }),
  )
  const handshakeSecret = Uint8Array.from(
    Buffer.from(
      hkdfSync(
        'sha256',
        shared,
        bytes(preload.sessionAuthKeyB64),
        concat(utf8('windshare/v2 handshake'), Uint8Array.of(0), transcriptHash),
        32,
      ),
    ),
  )
  const preloadKey = derive(handshakeSecret, 'windshare/v2 handshake/root-catalog', transcriptHash)
  const ciphertext = bytes(preload.rootPreloadCiphertextB64)
  const aad = concat(
    utf8('windshare/v2 handshake/root-catalog\0'),
    Uint8Array.of(SESSION_WIRE_VERSION),
    bytes(identity.shareInstanceB64),
    protocolSessionId,
    u32(ciphertext.byteLength),
  )
  expect(transcriptHash).toEqual(bytes(preload.transcriptHashB64))
  expect(protocolSessionId).toEqual(bytes(preload.protocolSessionIdB64))
  expect(handshakeSecret).toEqual(bytes(preload.handshakeSecretB64))
  expect(derive(handshakeSecret, 'windshare/v2 traffic/receiver-to-sender', transcriptHash)).toEqual(
    bytes(preload.receiverToSenderKeyB64),
  )
  expect(derive(handshakeSecret, 'windshare/v2 traffic/sender-to-receiver', transcriptHash)).toEqual(
    bytes(preload.senderToReceiverKeyB64),
  )
  expect(preloadKey).toEqual(bytes(preload.rootPreloadKeyB64))
  expect(aad).toEqual(bytes(preload.rootPreloadAadB64))
  expect(concat(header, ciphertext)).toEqual(bytes(preload.serverHelloFrameB64))

  const decipher = createDecipheriv('aes-256-gcm', preloadKey, new Uint8Array(12))
  decipher.setAAD(aad)
  decipher.setAuthTag(ciphertext.subarray(ciphertext.byteLength - AES_GCM_TAG_BYTES))
  const opened = Uint8Array.from(
    Buffer.concat([
      decipher.update(ciphertext.subarray(0, ciphertext.byteLength - AES_GCM_TAG_BYTES)),
      decipher.final(),
    ]),
  )
  expect(opened).toEqual(bytes(preload.rootPreloadPlaintextB64))
})

describe('R0 relay and ProtocolSession contract', () => {
  it('binds relay registration, X25519 traffic keys, and terminal envelopes', async () => {
    const relayEndpoints = namedCase<RelayEndpointVector>(
      sessionCases,
      'v2-relay-endpoint-normalization',
    )
    const transcript = namedCase<TranscriptVector>(
      sessionCases,
      'sender-authenticated-x25519-transcript',
    )
    const registration = namedCase<RegistrationVector>(
      sessionCases,
      'fresh-relay-registration-proof',
    )
    const operationError = namedCase<OperationErrorVector>(
      sessionCases,
      'sender-signed-operation-error',
    )
    const laneAttach = namedCase<LaneAttachVector>(sessionCases, 'sender-granted-lane-attach')
    const openResults = namedCase<OpenResultsVector>(
      sessionCases,
      'relative-lease-open-results',
    )
    const leaseResult = namedCase<LeaseResultVector>(sessionCases, 'renew-lease-result')
    const terminal = namedCase<TerminalVector>(sessionCases, 'sender-signed-session-terminal')
    const senderPublicKey = ed25519Public(bytes(identity.senderPublicKeyB64))
    const clientProof = hmacSha256(
      bytes(transcript.sessionAuthKeyB64),
      concat(utf8('windshare/v2 client-hello\0'), sha256(bytes(transcript.clientBodyB64))),
    )
    const serverPreimage = concat(
      utf8('windshare/v2 server-hello\0'),
      sha256(bytes(transcript.serverBodyB64)),
    )
    const transcriptHash = sha256(
      concat(bytes(transcript.clientHelloB64), bytes(transcript.serverHelloB64)),
    )
    const protocolSessionId = sha256(
      concat(utf8('windshare/v2 protocol-session\0'), transcriptHash),
    ).subarray(0, 16)
    const receiverPrivate = x25519Private(bytes(transcript.receiverPrivateB64))
    const shared = Uint8Array.from(
      diffieHellman({
        privateKey: receiverPrivate,
        publicKey: x25519Public(bytes(transcript.senderPublicB64)),
      }),
    )
    const handshakeInfo = concat(
      utf8('windshare/v2 handshake'),
      Uint8Array.of(0),
      transcriptHash,
    )
    const handshake = Uint8Array.from(
      Buffer.from(
        hkdfSync('sha256', shared, bytes(transcript.sessionAuthKeyB64), handshakeInfo, 32),
      ),
    )

    expect(clientProof).toEqual(bytes(transcript.clientProofB64))
    const baseClientHello = bytes(transcript.clientHelloB64)
    expect(baseClientHello).toHaveLength(134)
    expect(baseClientHello[5]).toBe(0)
    expect(concat(bytes(transcript.clientBodyB64), clientProof)).toEqual(baseClientHello)
    expect(
      verify(null, serverPreimage, senderPublicKey, bytes(transcript.serverSignatureB64)),
    ).toBe(true)
    expect(transcriptHash).toEqual(bytes(transcript.transcriptHashB64))
    expect(protocolSessionId).toEqual(bytes(transcript.protocolSessionIdB64))
    expect(shared).toEqual(bytes(transcript.sharedSecretB64))
    expect(handshake).toEqual(bytes(transcript.handshakeSecretB64))
    expect(
      derive(handshake, 'windshare/v2 traffic/receiver-to-sender', transcriptHash),
    ).toEqual(bytes(transcript.receiverToSenderKeyB64))
    expect(derive(handshake, 'windshare/v2 traffic/sender-to-receiver', transcriptHash)).toEqual(
      bytes(transcript.senderToReceiverKeyB64),
    )

    for (const endpointCase of relayEndpoints.cases) {
      const { name, relayBaseUrl } = endpointCase
      if (!endpointCase.accepted) {
        expect(() => canonicalRelayIdentity(relayBaseUrl), name).toThrow(TypeError)
        expect(() => canonicalRelayDialEndpoint(relayBaseUrl), name).toThrow(TypeError)
        await expect(canonicalRelayEndpoint(relayBaseUrl), name).rejects.toThrow(TypeError)
        continue
      }
      expect(canonicalRelayIdentity(relayBaseUrl), name).toBe(endpointCase.relayIdentityEndpoint)
      expect(canonicalRelayDialEndpoint(relayBaseUrl), name).toBe(endpointCase.dialEndpoint)
      const normalized = await canonicalRelayEndpoint(relayBaseUrl)
      expect(normalized.dialEndpoint).toBe(endpointCase.dialEndpoint)
      expect(normalized.relayIdentityEndpoint).toBe(endpointCase.relayIdentityEndpoint)
      expect(
        sha256(
          concat(
            utf8('windshare/v2 relay-identity\0'),
            utf8(normalized.relayIdentityEndpoint),
          ),
        ),
      ).toEqual(bytes(endpointCase.relayIdentityB64!))
    }

    const normalizedRegistrationEndpoint = await canonicalRelayEndpoint(registration.relayBaseUrl)
    expect(normalizedRegistrationEndpoint).toMatchObject({
      dialEndpoint: registration.dialEndpoint,
      relayIdentityEndpoint: registration.relayIdentityEndpoint,
    })
    const descriptorDigest = sha256(bytes(descriptorObjectVector.objectB64))
    const relayIdentity = sha256(
      concat(
        utf8('windshare/v2 relay-identity\0'),
        utf8(normalizedRegistrationEndpoint.relayIdentityEndpoint),
      ),
    )
    const registerPreimage = concat(
      utf8('windshare/v2 relay-register\0'),
      bytes(identity.shareIdRawB64),
      bytes(identity.shareInstanceB64),
      bytes(identity.pkHashB64),
      descriptorDigest,
      sha256(bytes(registration.resumeTokenB64)),
      relayIdentity,
      bytes(registration.challengeIdB64),
      bytes(registration.challengeNonceB64),
      u64(BigInt(registration.expiresAt)),
    )
    expect(descriptorDigest).toEqual(bytes(registration.descriptorDigestB64))
    expect(relayIdentity).toEqual(bytes(registration.relayIdentityB64))
    expect(sha256(bytes(registration.resumeTokenB64))).toEqual(
      bytes(registration.resumeTokenHashB64),
    )
    expect(registerPreimage).toEqual(bytes(registration.preimageB64))
    expect(verify(null, registerPreimage, senderPublicKey, bytes(registration.signatureB64))).toBe(
      true,
    )
    expect(
      concat(
        utf8('WS2R'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(identity.shareIdRawB64),
        bytes(identity.shareInstanceB64),
        bytes(identity.pkHashB64),
        descriptorDigest,
        bytes(registration.resumeTokenHashB64),
      ),
    ).toEqual(bytes(registration.registerInitB64))
    expect(
      concat(
        utf8('WS2Q'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(registration.challengeIdB64),
        bytes(registration.challengeNonceB64),
        u64(BigInt(registration.expiresAt)),
      ),
    ).toEqual(bytes(registration.registerChallengeB64))
    expect(
      concat(
        utf8('WS2P'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(identity.senderPublicKeyB64),
        bytes(registration.signatureB64),
      ),
    ).toEqual(bytes(registration.registerProofB64))
    const descriptorObject = bytes(descriptorObjectVector.objectB64)
    expect(
      concat(
        utf8('WS2U'),
        Uint8Array.of(2, 0, 0, 0),
        u32(descriptorObject.byteLength),
        descriptorObject,
      ),
    ).toEqual(bytes(registration.descriptorUploadB64))
    expect(
      concat(
        utf8('WS2K'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(identity.shareIdRawB64),
        bytes(identity.shareInstanceB64),
        descriptorDigest,
      ),
    ).toEqual(bytes(registration.registeredB64))
    expect(
      concat(utf8('WS2J'), Uint8Array.of(2, 0, 0, 0), bytes(identity.shareIdRawB64)),
    ).toEqual(bytes(registration.joinB64))
    expect(
      concat(
        utf8('WS2D'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(registration.relaySessionIdB64),
        u32(descriptorObject.byteLength),
        descriptorObject,
      ),
    ).toEqual(bytes(registration.descriptorDeliveryB64))

    const resumePreimage = concat(
      utf8('windshare/v2 relay-resume\0'),
      bytes(identity.shareIdRawB64),
      bytes(identity.shareInstanceB64),
      bytes(identity.pkHashB64),
      descriptorDigest,
      bytes(registration.resumeTokenHashB64),
      relayIdentity,
      bytes(registration.resumeChallengeIdB64),
      bytes(registration.resumeChallengeNonceB64),
      u64(BigInt(registration.resumeExpiresAt)),
    )
    expect(resumePreimage).toEqual(bytes(registration.resumePreimageB64))
    expect(
      verify(null, resumePreimage, senderPublicKey, bytes(registration.resumeSignatureB64)),
    ).toBe(true)
    expect(
      concat(
        utf8('WS2T'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(registration.resumeTokenB64),
      ),
    ).toEqual(bytes(registration.resumeCredentialB64))
    const stopPreimage = concat(
      utf8('windshare/v2 relay-stop\0'),
      bytes(identity.shareIdRawB64),
      bytes(identity.shareInstanceB64),
      bytes(identity.pkHashB64),
      relayIdentity,
      bytes(registration.stopIdB64),
      bytes(registration.stopChallengeIdB64),
      bytes(registration.stopChallengeNonceB64),
      u64(BigInt(registration.stopExpiresAt)),
    )
    expect(stopPreimage).toEqual(bytes(registration.stopPreimageB64))
    expect(verify(null, stopPreimage, senderPublicKey, bytes(registration.stopSignatureB64))).toBe(
      true,
    )
    expect(
      concat(
        utf8('WS2X'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(identity.shareIdRawB64),
        bytes(identity.shareInstanceB64),
        bytes(identity.pkHashB64),
        relayIdentity,
        bytes(registration.stopIdB64),
      ),
    ).toEqual(bytes(registration.stopInitB64))
    expect(
      concat(
        utf8('WS2Q'),
        Uint8Array.of(2, 2, 0, 0),
        bytes(registration.stopChallengeIdB64),
        bytes(registration.stopChallengeNonceB64),
        u64(BigInt(registration.stopExpiresAt)),
      ),
    ).toEqual(bytes(registration.stopChallengeB64))
    expect(
      concat(
        utf8('WS2V'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(identity.senderPublicKeyB64),
        bytes(registration.stopSignatureB64),
      ),
    ).toEqual(bytes(registration.stopProofB64))
    expect(
      concat(
        utf8('WS2Y'),
        Uint8Array.of(2, 0, 0, 0),
        bytes(registration.stopIdB64),
      ),
    ).toEqual(bytes(registration.stoppedB64))

    const openedOperationError = expectSenderControl(operationError)
    expect(openedOperationError.messageKind).toBe(10)
    expect(openedOperationError.operationId).toBe(BigInt(operationError.operationId))

    const openedGrant = expectSenderControl({
      shareInstanceB64: laneAttach.shareInstanceB64,
      protocolSessionIdB64: laneAttach.protocolSessionIdB64,
      laneId: laneAttach.grantLaneId,
      laneEpoch: laneAttach.grantLaneEpoch,
      sequence: laneAttach.grantSequence,
      trafficKeyB64: laneAttach.senderToReceiverKeyB64,
      semanticBodyCborB64: laneAttach.grantSemanticBodyCborB64,
      plaintextB64: laneAttach.grantPlaintextB64,
      aadB64: laneAttach.grantAadB64,
      envelopeB64: laneAttach.grantEnvelopeB64,
    })
    expect(openedGrant.messageKind).toBe(12)
    expect(openedGrant.operationId).toBe(BigInt(laneAttach.grantOperationId))
    expect(laneAttach.attachedLaneEpoch).toBe(laneAttach.grantLaneEpoch + 1)
    const laneHelloBase = bytes(laneAttach.laneHelloBaseB64)
    const laneHelloProof = hmacSha256(
      bytes(laneAttach.receiverToSenderKeyB64),
      concat(utf8('windshare/v2 lane-hello\0'), laneHelloBase),
    )
    expect(laneHelloProof).toEqual(bytes(laneAttach.laneHelloProofB64))
    expect(concat(laneHelloBase, laneHelloProof)).toEqual(bytes(laneAttach.laneHelloB64))
    const laneAckBody = bytes(laneAttach.laneAckBodyB64)
    expect(
      verify(
        null,
        concat(utf8('windshare/v2 lane-accept\0'), sha256(laneAckBody)),
        senderPublicKey,
        bytes(laneAttach.laneAckSignatureB64),
      ),
    ).toBe(true)
    expect(concat(laneAckBody, bytes(laneAttach.laneAckSignatureB64))).toEqual(
      bytes(laneAttach.laneAckB64),
    )

    const expectedOpenResultsBody = new Map<number, unknown>([
          [0, 1],
          [
            1,
            [
              [
                bytes(openResults.fileIdB64),
                0,
                bytes(openResults.revisionObjectB64),
                bytes(openResults.leaseIdB64),
                Number(openResults.leaseTtlMilliseconds),
                Number(openResults.renewAfterMilliseconds),
              ],
            ],
          ],
        ])
    const expectedOpenResults = Uint8Array.from(
      encode(
        expectedOpenResultsBody,
        rfc8949EncodeOptions,
      ),
    )
    expect(expectedOpenResults).toEqual(bytes(openResults.semanticBodyCborB64))
    expect(Number(openResults.leaseTtlMilliseconds)).toBe(120_000)
    expect(Number(openResults.renewAfterMilliseconds)).toBe(60_000)
    const openedOpenResults = expectSenderControl(openResults)
    expect(openedOpenResults.messageKind).toBe(4)
    expect(openedOpenResults.operationId).toBe(BigInt(openResults.operationId))

    const expectedLeaseResultBody = new Map<number, unknown>([
      [0, 1],
      [1, bytes(leaseResult.leaseIdB64)],
      [2, Number(leaseResult.leaseTtlMilliseconds)],
      [3, Number(leaseResult.renewAfterMilliseconds)],
    ])
    const expectedLeaseResult = Uint8Array.from(
      encode(
        expectedLeaseResultBody,
        rfc8949EncodeOptions,
      ),
    )
    expect(expectedLeaseResult).toEqual(bytes(leaseResult.semanticBodyCborB64))
    const openedLeaseResult = expectSenderControl(leaseResult)
    expect(openedLeaseResult.messageKind).toBe(15)
    expect(openedLeaseResult.operationId).toBe(BigInt(leaseResult.operationId))

    const openedTerminal = expectSenderControl(terminal)
    expect(openedTerminal.messageKind).toBe(11)
    expect(openedTerminal.operationId).toBeNull()
    expect(openedTerminal.body.get(1)).toBe(0x1008)
    expect(openedTerminal.body.get(2)).toBe('Sender stopped')
  })

})

describe('R0 resource and state-machine contract', () => {
  it('enforces fragment geometry and state-machine boundary semantics', () => {
    const encoded = bytes(fragment.fragmentPlaintextB64)
    const header = Buffer.from(encoded.subarray(0, FRAGMENT_HEADER_BYTES))
    const payload = encoded.subarray(FRAGMENT_HEADER_BYTES)
    expect(encoded.subarray(0, 4)).toEqual(Uint8Array.of(1, 8, 1, 0))
    expect(header.readBigUInt64BE(4)).toBe(BigInt(fragment.operationId))
    expect(encoded.subarray(12, 28)).toEqual(bytes(fragment.recordIdB64))
    expect(header.readUInt32BE(28)).toBe(fragment.fragmentIndex)
    expect(header.readUInt32BE(32)).toBe(fragment.fragmentCount)
    expect(header.readUInt32BE(36)).toBe(Number(fragment.totalLength))
    expect(header.readUInt32BE(40)).toBe(Number(fragment.payloadLength))
    expect(payload.byteLength).toBe(Number(fragment.totalLength))
    expect(sha256(payload).subarray(0, 16)).toEqual(bytes(fragment.recordIdB64))
    expect(fragment.maxOperationPlaintextBytes + OPERATION_HEADER_BYTES + OPERATION_NONCE_BYTES + AES_GCM_TAG_BYTES).toBe(
      fragment.maxFrameBytes,
    )
    expect(fragment.maxFragmentPayloadBytes + FRAGMENT_HEADER_BYTES).toBe(
      fragment.maxOperationPlaintextBytes,
    )
    expect(fragment.maxFrameBytes).toBe(MAX_FRAME_BYTES)
    expect(fragment.maxFrameBytes).toBe(ENVELOPE_MAXIMUM_BYTES)
    expect(fragment.maxFragmentPayloadBytes).toBe(FRAGMENT_PAYLOAD_BYTES)
    expect(fragment.maxBlockRecordBytes).toBe(MAXIMUM_CHUNK_BYTES + 512)
    expect(fragment.fragmentTimeoutSeconds).toBe(FRAGMENT_INACTIVITY_TIMEOUT_MILLISECONDS / 1_000)
    expect(
      validSingleFragment(
        encoded,
        BigInt(fragment.operationId),
        bytes(fragment.recordIdB64),
        fragment.maxFragmentPayloadBytes,
        fragment.maxBlockRecordBytes,
      ),
    ).toBe(true)
    const fragmentMutations = new Map<string, (value: Uint8Array) => void>([
      ['operation-id', (value) => { value[4] = value[4]! ^ 1 }],
      ['record-id', (value) => { value[12] = value[12]! ^ 1 }],
      ['index', (value) => {
        Buffer.from(value.buffer, value.byteOffset, value.byteLength).writeUInt32BE(1, 28)
      }],
      ['count', (value) => {
        Buffer.from(value.buffer, value.byteOffset, value.byteLength).writeUInt32BE(2, 32)
      }],
      ['total-length', (value) => {
        Buffer.from(value.buffer, value.byteOffset, value.byteLength).writeUInt32BE(
          Number(fragment.totalLength) + 1,
          36,
        )
      }],
      ['payload-length', (value) => {
        Buffer.from(value.buffer, value.byteOffset, value.byteLength).writeUInt32BE(
          Number(fragment.payloadLength) + 1,
          40,
        )
      }],
      ['last-flag', (value) => { value[2] = 0 }],
    ])
    expect([...fragmentMutations.keys(), 'conflicting-duplicate']).toEqual(
      fragment.mutationsRejected,
    )
    for (const [name, mutate] of fragmentMutations) {
      const candidate = encoded.slice()
      mutate(candidate)
      expect(
        validSingleFragment(
          candidate,
          BigInt(fragment.operationId),
          bytes(fragment.recordIdB64),
          fragment.maxFragmentPayloadBytes,
          fragment.maxBlockRecordBytes,
        ),
        name,
      ).toBe(false)
    }
    const conflictingDuplicate = encoded.slice()
    conflictingDuplicate[conflictingDuplicate.byteLength - 1] =
      conflictingDuplicate[conflictingDuplicate.byteLength - 1]! ^ 1
    expect(fragmentDuplicateConflicts(encoded, conflictingDuplicate)).toBe(true)

    expect(maximumFragment.recordPattern).toBe('byte((index*31+7)&255)')
    const maximumRecord = new Uint8Array(Number(maximumFragment.recordLength))
    for (let index = 0; index < maximumRecord.byteLength; index++) {
      maximumRecord[index] = (index * 31 + 7) & 0xff
    }
    expect(sha256(maximumRecord)).toEqual(bytes(maximumFragment.recordDigestB64))
    const maximumRecordId = sha256(maximumRecord).subarray(0, 16)
    expect(maximumRecordId).toEqual(bytes(maximumFragment.recordIdB64))
    const maximumFragments: Uint8Array[] = []
    for (let index = 0; index < maximumFragment.fragmentCount; index++) {
      const start = index * maximumFragment.maxFragmentPayloadBytes
      const end = Math.min(start + maximumFragment.maxFragmentPayloadBytes, maximumRecord.length)
      const fragmentHeader = Buffer.alloc(FRAGMENT_HEADER_BYTES)
      fragmentHeader[0] = 1
      fragmentHeader[1] = 8
      fragmentHeader[2] = index === maximumFragment.fragmentCount - 1 ? 1 : 0
      fragmentHeader.writeBigUInt64BE(BigInt(maximumFragment.operationId), 4)
      fragmentHeader.set(maximumRecordId, 12)
      fragmentHeader.writeUInt32BE(index, 28)
      fragmentHeader.writeUInt32BE(maximumFragment.fragmentCount, 32)
      fragmentHeader.writeUInt32BE(maximumRecord.length, 36)
      fragmentHeader.writeUInt32BE(end - start, 40)
      maximumFragments.push(concat(fragmentHeader, maximumRecord.subarray(start, end)))
    }
    expect(
      maximumFragments.map((value) => Buffer.from(sha256(value)).toString('base64')),
    ).toEqual(maximumFragment.fragmentDigestsB64)
    expect(maximumFragments[0]).toEqual(bytes(maximumFragment.firstFragmentB64))
    expect(maximumFragments.at(-1)).toEqual(bytes(maximumFragment.lastFragmentB64))
    expect(maximumFragments[0]!.byteLength).toBe(maximumFragment.maxOperationPlaintextBytes)
    expect(maximumFragments.at(-1)!.byteLength - FRAGMENT_HEADER_BYTES).toBe(
      Number(maximumFragment.lastPayloadLength),
    )

    const limits = semantics.find((value) => value.name === 'frozen-limits')?.values
    expect(DESCRIPTOR_OBJECT_BYTES).toBe(RELAY_MAX_DESCRIPTOR_BYTES)
    expect(limits).toEqual({
      clientHelloReplaySeconds: '300',
      joinStartingSeconds: '5',
      leaseMaximumSeconds: '7200',
      leaseRenewWindowSeconds: String(LEASE_RENEW_AFTER_MILLISECONDS / 1_000),
      leaseTTLSeconds: String(LEASE_TTL_MILLISECONDS / 1_000),
      logicalLanesSession: '16',
      maxBlockRequestIndices: String(MAXIMUM_REQUESTED_BLOCKS),
      maxCatalogPageBytes: String(MAX_CATALOG_PAYLOAD_BYTES),
      maxCatalogPageEntries: String(CATALOG_PAGE_ENTRIES),
      maxChunkBytes: String(MAXIMUM_CHUNK_BYTES),
      maxDescriptorBytes: String(DESCRIPTOR_OBJECT_BYTES),
      maxDirectoryEntries: String(CATALOG_DIRECTORY_ENTRIES),
      maxFileBytes: String(Number.MAX_SAFE_INTEGER),
      maxFrameBytes: String(MAX_FRAME_BYTES),
      maxInitialRangesPerFile: '256',
      maxInitialRangesPerOpen: '1024',
      maxOpaqueCiphertextBytes: String(RELAY_MAX_OPAQUE_CIPHERTEXT_BYTES),
      maxOpenBatch: String(MAXIMUM_OPEN_BATCH),
      maxSelectedRootNameBytes: '1048576',
      maxSelectedRoots: '4096',
      minChunkBytes: String(MINIMUM_CHUNK_BYTES),
      operationReplayWindow: '65536',
      reassemblyOperation: String(MAXIMUM_CHUNK_BYTES + 512),
      relayChallengeSeconds: '30',
      relaySessionTombstoneSeconds: '60',
      revisionGraceSeconds: '120',
      senderCrashGraceSeconds: '60',
    })

    const errorDomains = semantics.find((value) => value.name === 'error-domains') as
      | (SemanticsVector & {
          readonly session: Readonly<Record<string, number>>
          readonly directory: Readonly<Record<string, number>>
          readonly revision: Readonly<Record<string, number>>
          readonly block: Readonly<Record<string, number>>
          readonly peer: Readonly<Record<string, number>>
        })
      | undefined
    expect(errorDomains).toEqual({
      name: 'error-domains',
      session: {
        auth: 0x1001,
        'replay-sequence': 0x1002,
        malformed: 0x1003,
        version: 0x1004,
        budget: 0x1005,
        'sender-signature': 0x1006,
        'illegal-terminal': 0x1007,
        'sender-stopped': 0x1008,
      },
      directory: {
        stale: 0x2001,
        permission: 0x2002,
        collision: 0x2003,
        'too-wide': 0x2004,
        budget: 0x2005,
        'permanent-io': 0x2006,
        'transient-io': 0x2007,
        cancelled: 0x2008,
      },
      revision: {
        stale: 0x3001,
        'not-found': 0x3002,
        unreadable: 0x3003,
        'unsupported-stability': 0x3004,
        quota: 0x3005,
        'lease-expired': 0x3006,
        drift: 0x3007,
        'invalid-lease': 0x3008,
        busy: 0x3009,
        unavailable: 0x300a,
      },
      block: {
        'invalid-ref': 0x4001,
        'out-of-range': 0x4002,
        'object-auth': 0x4003,
        'fragment-conflict': 0x4004,
        timeout: 0x4005,
        cancelled: 0x4006,
      },
      peer: {
        negotiation: 0x5001,
        timeout: 0x5002,
        candidates: 0x5003,
        admission: 0x5004,
        capacity: 0x500c,
      },
    })
    expect(semantics.find((value) => value.name === 'relay-registration-errors')).toEqual({
      name: 'relay-registration-errors',
      codes: {
        malformed: RELAY_ERROR.malformed,
        'unsupported-mode': RELAY_ERROR.unsupportedMode,
        'share-id-collision': RELAY_ERROR.shareIdCollision,
        'already-registered': RELAY_ERROR.alreadyRegistered,
        'challenge-expired': RELAY_ERROR.challengeExpired,
        'invalid-proof': RELAY_ERROR.invalidProof,
        'descriptor-invalid': RELAY_ERROR.descriptorInvalid,
        'not-found': RELAY_ERROR.notFound,
        starting: RELAY_ERROR.starting,
        admission: RELAY_ERROR.admission,
        stopped: RELAY_ERROR.stopped,
        'resume-stale': RELAY_ERROR.resumeStale,
        'access-denied': RELAY_ERROR.accessDenied,
        'access-unavailable': RELAY_ERROR.accessUnavailable,
      },
    })
  })
})
