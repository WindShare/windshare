import { createEd25519Verifier } from '../../src/crypto/ed25519'
import { decodeShareDescriptor } from '../../src/catalog/records'
import { describe, expect, it } from 'vitest'

import { openDescriptorObjectBootstrap } from '../../src/crypto/sender-object'
import { deriveSuite02DescriptorKey, deriveSuite02SessionAuthKey } from '../../src/crypto/suite02-key-derivation'
import {
  cloneSuite02Capability,
  decodeSuite02CapabilityKey,
  encodeSuite02CapabilityKey,
  parseSuite02CapabilityLink,
  suite02SenderKeyHash,
} from '../../src/crypto/suite02-link'
import { decodePortableCapability, MAX_PORTABLE_CAPABILITY_BYTES } from '../../src/crypto/suite02-portable'
import { SUITE02_KEY_BYTES, SUITE02_SHARE_ID_BYTES } from '../../src/crypto/suite02-format'
import {
  LaneResponseAuthority,
  LANE_REJECT,
  decodeLaneHello,
  encodeLaneHello,
  laneAcceptBody,
  laneRejectBody,
  verifyLaneAccept,
  verifyLaneReject,
} from '../../src/session/lane-codec'
import { canonicalRelayDialEndpoint, canonicalRelayEndpoint } from '../../src/network/contracts/relay-endpoint'
import {
  CHALLENGE_PURPOSE,
  REGISTRATION_MODE,
  RELAY_ERROR,
  decodeChallenge,
  decodeConnectionProbe,
  decodeConnectionProbeAck,
  decodeDescriptorDelivery,
  decodeDescriptorUpload,
  decodeJoin,
  decodeOpaqueRoute,
  decodeRegisterInit,
  decodeRegisterProof,
  decodeRegistered,
  decodeRelayError,
  decodeResumeCredential,
  decodeSessionRetired,
  decodeSessionCredit,
  decodeSessionAdmitted,
  decodeStopInit,
  decodeStopProof,
  decodeStopped,
  encodeChallenge,
  encodeConnectionProbe,
  encodeConnectionProbeAck,
  encodeDescriptorDelivery,
  encodeDescriptorUpload,
  encodeJoin,
  encodeOpaqueRoute,
  encodeRegisterInit,
  encodeRegisterProof,
  encodeRegistered,
  encodeRelayError,
  encodeResumeCredential,
  encodeSessionRetired,
  encodeSessionCredit,
  encodeSessionAdmitted,
  encodeStopInit,
  encodeStopProof,
  encodeStopped,
  registrationProofPreimage,
  stopProofPreimage,
  type Challenge,
  type RegisterInit,
  type StopInit,
} from '../../src/transport/relay/protocol'
import { b64ToBytes, loadVectorFile, type VectorCase } from '../vectors'
import { descriptorObjectVector } from './delivery-vectors'

interface IdentityVector extends VectorCase {
  readonly readSecretB64: string
  readonly senderPublicKeyB64: string
  readonly pkHashB64: string
  readonly shareInstanceB64: string
  readonly shareIdRawB64: string
  readonly shareId: string
  readonly keyString: string
  readonly links: readonly {
    readonly name: string
    readonly url: string
    readonly relays: readonly string[]
    readonly dialEndpoints: readonly string[]
    readonly nodeAliases: readonly string[]
    readonly portableB64: string
  }[]
  readonly rejectedPortable: readonly { readonly name: string; readonly portableB64: string }[]
  readonly copiedLinks: readonly {
    readonly name: string
    readonly url: string
    readonly accepted: boolean
    readonly relays?: readonly string[]
    readonly nodeAliases?: readonly string[]
  }[]
  readonly descriptorKeyB64: string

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
  readonly sessionRetiredB64: string
  readonly sessionCreditB64: string
  readonly sessionAdmittedB64: string
  readonly sessionRetiredRelaySessionIdB64: string
  readonly stoppedErrorB64: string
  readonly resumeStaleErrorB64: string
  readonly connectionProbeNonce: string
  readonly connectionProbeB64: string
  readonly connectionProbeAckB64: string
}

interface SessionCreditVector extends VectorCase {
  readonly relaySessionIdB64: string
  readonly grants: readonly {
    readonly name: string
    readonly frames: number
    readonly bytes: number
    readonly encodedB64: string
  }[]
}

interface LaneVector extends VectorCase {
  readonly shareInstanceB64: string
  readonly protocolSessionIdB64: string
  readonly attachedLaneId: number
  readonly attachedLaneEpoch: number
  readonly grantOperationId: string
  readonly attachNonceB64: string
  readonly receiverToSenderKeyB64: string
  readonly laneHelloB64: string
  readonly laneAckBodyB64: string
  readonly laneAckB64: string
  readonly laneRejectCode: number
  readonly laneRejectRetryAfterMilliseconds: number
  readonly laneRejectBodyB64: string
  readonly laneRejectB64: string
}

interface RelayEndpointCase {
  readonly relayBaseUrl: string
  readonly accepted: boolean
  readonly dialEndpoint?: string
  readonly relayIdentityEndpoint?: string
  readonly relayIdentityB64?: string
}

interface RelayEndpointVector extends VectorCase {
  readonly cases: readonly RelayEndpointCase[]
}

interface TranscriptVector extends VectorCase {
  readonly sessionAuthKeyB64: string
}

const identity = loadVectorFile(
  new URL('../../../core/testvectors/v2-identity.json', import.meta.url),
).cases[0] as IdentityVector
const sessionCases = loadVectorFile(
  new URL('../../../core/testvectors/v2-session.json', import.meta.url),
).cases
const semanticCases = loadVectorFile(
  new URL('../../../core/testvectors/v2-semantics.json', import.meta.url),
).cases

function bytes(encoded: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(b64ToBytes(encoded))
}

function named<T extends VectorCase>(name: string): T {
  const result = sessionCases.find((candidate) => candidate.name === name)
  if (result === undefined) throw new Error(`missing vector ${name}`)
  return result as T
}

async function verifyEd25519(
  preimage: Uint8Array,
  signature: Uint8Array,
  publicKey = bytes(identity.senderPublicKeyB64),
): Promise<boolean> {
  const key = await crypto.subtle.importKey('raw', publicKey, 'Ed25519', false, ['verify'])
  return crypto.subtle.verify('Ed25519', key, Uint8Array.from(signature), Uint8Array.from(preimage))
}

function flip(value: Uint8Array, offset = 0): Uint8Array<ArrayBuffer> {
  const result = value.slice()
  result[offset] = result[offset]! ^ 1
  return result
}

describe('suite-02 Web runtime contract', () => {
  it('resolves Go-generated compact and explicit relay links identically', async () => {
    for (const test of identity.links) {
      const parsed = await parseSuite02CapabilityLink(test.url)
      expect(parsed.relays, test.name).toEqual(test.relays)
      expect(parsed.nodeAliases, test.name).toEqual(test.nodeAliases)
      expect(parsed.shareId, test.name).toBe(identity.shareId)
      expect(parsed.readSecret, test.name).toEqual(bytes(identity.readSecretB64))
      expect(parsed.pkHash, test.name).toEqual(bytes(identity.pkHashB64))
    }
  })

  it('accepts Go deliveries without a page and retains the original identity and dial routes across retries', async () => {
    for (const test of identity.links) {
      const fromLink = await parseSuite02CapabilityLink(test.url)
      const delivery = Buffer.from(test.portableB64, 'base64')
      const decoding = decodePortableCapability(delivery)
      delivery.fill(0)
      const retained = await decoding
      const attempt = cloneSuite02Capability(retained)
      attempt.readSecret.fill(0)
      attempt.pkHash.fill(0)
      attempt.shareIdRaw.fill(0)
      const retry = cloneSuite02Capability(retained)
      expect(fromLink.relays.map(canonicalRelayDialEndpoint), test.name).toEqual(test.dialEndpoints)
      expect({ ...retry, relays: retry.relays.map(canonicalRelayDialEndpoint) }, test.name)
        .toEqual({ ...fromLink, relays: test.dialEndpoints })
    }
  })

  it('rejects ambiguous or invalid portable routes before opening a share', async () => {
    for (const test of identity.rejectedPortable) {
      await expect(decodePortableCapability(bytes(test.portableB64)), test.name)
        .rejects.toMatchObject({ code: 'malformed-link' })
    }
  })

  it('rejects unknown formats, substituted identities and incomplete or extended deliveries', async () => {
    const valid = bytes(identity.links.find(test => test.name === 'relay-query')!.portableB64)
    const idOffset = 1 + SUITE02_KEY_BYTES
    for (const offset of [0, 1, idOffset - 1, idOffset, idOffset + SUITE02_SHARE_ID_BYTES - 1]) {
      await expect(decodePortableCapability(flip(valid, offset))).rejects.toThrow()
    }
    for (let end = 0; end < valid.length; end++) {
      await expect(decodePortableCapability(valid.subarray(0, end))).rejects.toThrow()
    }
    await expect(decodePortableCapability(Uint8Array.of(...valid, 0))).rejects.toThrow()
    const oversized = new Uint8Array(MAX_PORTABLE_CAPABILITY_BYTES + 1).fill(0x61)
    oversized.set(valid)
    const lengthOffset = idOffset + SUITE02_SHARE_ID_BYTES + 2
    const lengths = new DataView(oversized.buffer)
    lengths.setUint16(lengthOffset, MAX_PORTABLE_CAPABILITY_BYTES - lengthOffset - 2)
    await expect(decodePortableCapability(oversized.subarray(0, MAX_PORTABLE_CAPABILITY_BYTES)))
      .resolves.toMatchObject({ shareId: identity.shareId })
    lengths.setUint16(lengthOffset, oversized.length - lengthOffset - 2)
    await expect(decodePortableCapability(oversized)).rejects.toThrow()
  })

  it('accepts and rejects copied link spellings exactly as Go does', async () => {
    for (const test of identity.copiedLinks) {
      const parsed = parseSuite02CapabilityLink(test.url)
      if (!test.accepted) {
        await expect(parsed, test.name).rejects.toThrow()
        continue
      }
      const capability = await parsed
      expect(capability.shareId, test.name).toBe(identity.shareId)
      expect(capability.relays, test.name).toEqual(test.relays)
      expect(capability.nodeAliases, test.name).toEqual(test.nodeAliases ?? [])
      expect(capability.readSecret, test.name).toEqual(bytes(identity.readSecretB64))
    }
  })

  it('derives capability identity and the descriptor and session-auth keys', async () => {
    const capability = await decodeSuite02CapabilityKey(identity.keyString)
    expect(capability.readSecret).toEqual(bytes(identity.readSecretB64))
    expect(capability.pkHash).toEqual(bytes(identity.pkHashB64))
    expect(capability.shareIdRaw).toEqual(bytes(identity.shareIdRawB64))
    expect(capability.shareId).toBe(identity.shareId)
    expect(await suite02SenderKeyHash(bytes(identity.senderPublicKeyB64))).toEqual(capability.pkHash)
    const encoded = await encodeSuite02CapabilityKey(capability.readSecret, capability.pkHash)
    expect(encoded.encoded).toBe(identity.keyString)
    const parsed = await parseSuite02CapabilityLink(
      `https://share.example/s/${identity.shareId}?r=https%3A%2F%2Frelay.example#${identity.keyString}`,
    )
    expect(parsed.shareId).toBe(identity.shareId)
    expect(parsed.relays).toEqual(['https://relay.example'])

    expect(await deriveSuite02DescriptorKey(capability.readSecret, capability.pkHash)).toEqual(
      bytes(identity.descriptorKeyB64),
    )
    const transcript = named<TranscriptVector>('sender-authenticated-x25519-transcript')
    expect(
      await deriveSuite02SessionAuthKey(capability.readSecret, bytes(identity.shareInstanceB64)),
    ).toEqual(bytes(transcript.sessionAuthKeyB64))

    await expect(decodeSuite02CapabilityKey(`${identity.keyString}=`)).rejects.toThrow()
    await expect(
      parseSuite02CapabilityLink(
        `https://share.example/s/${flip(capability.shareIdRaw)[0]}#${identity.keyString}`,
      ),
    ).rejects.toThrow()
    await expect(deriveSuite02DescriptorKey(new Uint8Array(16), new Uint8Array(15))).rejects.toThrow()
  })

  it('opens the Go descriptor and rejects corrupted seal, sender, and route', async () => {
    const route = await decodeSuite02CapabilityKey(identity.keyString)
    const key = await deriveSuite02DescriptorKey(route.readSecret, route.pkHash)
    const object = bytes(descriptorObjectVector.objectB64)
    const identifySender = (candidate: Uint8Array) => decodeShareDescriptor(candidate).sender
    const open = (encoded: Uint8Array, material = key) =>
      openDescriptorObjectBootstrap(route, material, encoded, identifySender)

    expect(key).toEqual(bytes(descriptorObjectVector.keyB64))
    await expect(open(object)).resolves.toEqual(bytes(descriptorObjectVector.canonicalCborB64))
    const prefixEnd = object.length - 64
    for (const offset of [8, 20, prefixEnd - 17, prefixEnd - 1]) {
      await expect(open(flip(object, offset))).rejects.toMatchObject({ kind: 'authentication' })
    }
    await expect(open(flip(object, object.length - 1))).rejects.toMatchObject({ kind: 'signature' })
    const previousVersion = object.slice()
    previousVersion[0] = 2
    await expect(open(previousVersion)).rejects.toMatchObject({ kind: 'malformed' })
    await expect(open(object, flip(key))).rejects.toMatchObject({ kind: 'authentication' })
    const wrongSender = {
      publicKey: flip(bytes(identity.senderPublicKeyB64)),
      verify: async () => true,
    }
    await expect(openDescriptorObjectBootstrap(route, key, object, () => wrongSender))
      .rejects.toMatchObject({ kind: 'signature' })

    const wrongShare = { ...route, shareIdRaw: flip(route.shareIdRaw) }
    await expect(openDescriptorObjectBootstrap(wrongShare, key, object, identifySender))
      .rejects.toMatchObject({ kind: 'binding' })
    const otherRoute = await encodeSuite02CapabilityKey(route.readSecret, flip(route.pkHash))
    await expect(openDescriptorObjectBootstrap(otherRoute, key, object, identifySender))
      .rejects.toMatchObject({ kind: 'authentication' })
  })

})

describe('suite-02 relay runtime contract', () => {
  it('reconstructs purpose-bound relay controls and opaque routing', async () => {
    const vector = named<RegistrationVector>('fresh-relay-registration-proof')
    const endpointVector = named<RelayEndpointVector>('v2-relay-endpoint-normalization')
    for (const endpointCase of endpointVector.cases) {
      if (!endpointCase.accepted) {
        await expect(canonicalRelayEndpoint(endpointCase.relayBaseUrl)).rejects.toThrow()
        continue
      }
      const normalized = await canonicalRelayEndpoint(endpointCase.relayBaseUrl)
      expect(normalized.dialEndpoint).toBe(endpointCase.dialEndpoint)
      expect(normalized.relayIdentityEndpoint).toBe(endpointCase.relayIdentityEndpoint)
      expect(normalized.relayIdentity).toEqual(bytes(endpointCase.relayIdentityB64!))
    }
    const endpoint = await canonicalRelayEndpoint(vector.relayBaseUrl)
    expect(endpoint.dialEndpoint).toBe(vector.dialEndpoint)
    expect(endpoint.relayIdentityEndpoint).toBe(vector.relayIdentityEndpoint)
    expect(endpoint.relayIdentity).toEqual(bytes(vector.relayIdentityB64))
    expect(endpoint.relayIdentityEndpoint).not.toContain('?')

    const init: RegisterInit = {
      mode: REGISTRATION_MODE.fresh,
      shareId: bytes(identity.shareIdRawB64),
      shareInstance: bytes(identity.shareInstanceB64),
      pkHash: bytes(identity.pkHashB64),
      descriptorDigest: bytes(vector.descriptorDigestB64),
      resumeTokenHash: bytes(vector.resumeTokenHashB64),
    }
    const challenge: Challenge = {
      purpose: CHALLENGE_PURPOSE.register,
      id: bytes(vector.challengeIdB64),
      nonce: bytes(vector.challengeNonceB64),
      expiresAtUnixSeconds: BigInt(vector.expiresAt),
    }
    const registerInit = await encodeRegisterInit(init)
    expect(registerInit).toEqual(bytes(vector.registerInitB64))
    expect(await decodeRegisterInit(registerInit)).toEqual(init)
    expect(encodeChallenge(challenge)).toEqual(bytes(vector.registerChallengeB64))
    expect(decodeChallenge(bytes(vector.registerChallengeB64))).toEqual(challenge)
    const registerPreimage = await registrationProofPreimage(
      init,
      challenge,
      endpoint.relayIdentity,
    )
    expect(registerPreimage).toEqual(bytes(vector.preimageB64))
    expect(await verifyEd25519(registerPreimage, bytes(vector.signatureB64))).toBe(true)
    const registerProof = encodeRegisterProof({
      mode: init.mode,
      senderPublicKey: bytes(identity.senderPublicKeyB64),
      signature: bytes(vector.signatureB64),
    })
    expect(registerProof).toEqual(bytes(vector.registerProofB64))
    expect(decodeRegisterProof(registerProof).mode).toBe(REGISTRATION_MODE.fresh)

    const resumeInit = { ...init, mode: REGISTRATION_MODE.resume } as const
    const resumeChallenge: Challenge = {
      purpose: CHALLENGE_PURPOSE.resume,
      id: bytes(vector.resumeChallengeIdB64),
      nonce: bytes(vector.resumeChallengeNonceB64),
      expiresAtUnixSeconds: BigInt(vector.resumeExpiresAt),
    }
    expect(await encodeRegisterInit(resumeInit)).toEqual(bytes(vector.resumeInitB64))
    expect(encodeChallenge(resumeChallenge)).toEqual(bytes(vector.resumeChallengeB64))
    const resumePreimage = await registrationProofPreimage(
      resumeInit,
      resumeChallenge,
      endpoint.relayIdentity,
    )
    expect(resumePreimage).toEqual(bytes(vector.resumePreimageB64))
    expect(await verifyEd25519(resumePreimage, bytes(vector.resumeSignatureB64))).toBe(true)
    expect(
      encodeRegisterProof({
        mode: REGISTRATION_MODE.resume,
        senderPublicKey: bytes(identity.senderPublicKeyB64),
        signature: bytes(vector.resumeSignatureB64),
      }),
    ).toEqual(bytes(vector.resumeProofB64))
    expect(encodeResumeCredential(bytes(vector.resumeTokenB64))).toEqual(
      bytes(vector.resumeCredentialB64),
    )
    expect(decodeResumeCredential(bytes(vector.resumeCredentialB64))).toEqual(
      bytes(vector.resumeTokenB64),
    )

    const stopInit: StopInit = {
      shareId: init.shareId,
      shareInstance: init.shareInstance,
      pkHash: init.pkHash,
      relayIdentity: endpoint.relayIdentity,
      stopId: bytes(vector.stopIdB64),
    }
    const stopChallenge: Challenge = {
      purpose: CHALLENGE_PURPOSE.stop,
      id: bytes(vector.stopChallengeIdB64),
      nonce: bytes(vector.stopChallengeNonceB64),
      expiresAtUnixSeconds: BigInt(vector.stopExpiresAt),
    }
    expect(await encodeStopInit(stopInit)).toEqual(bytes(vector.stopInitB64))
    expect(await decodeStopInit(bytes(vector.stopInitB64))).toEqual(stopInit)
    expect(encodeChallenge(stopChallenge)).toEqual(bytes(vector.stopChallengeB64))
    const stopPreimage = await stopProofPreimage(stopInit, stopChallenge)
    expect(stopPreimage).toEqual(bytes(vector.stopPreimageB64))
    expect(await verifyEd25519(stopPreimage, bytes(vector.stopSignatureB64))).toBe(true)
    expect(
      encodeStopProof({
        senderPublicKey: bytes(identity.senderPublicKeyB64),
        signature: bytes(vector.stopSignatureB64),
      }),
    ).toEqual(bytes(vector.stopProofB64))
    expect(decodeStopProof(bytes(vector.stopProofB64)).signature).toEqual(
      bytes(vector.stopSignatureB64),
    )

    const descriptor = bytes(descriptorObjectVector.objectB64)
    expect(encodeDescriptorUpload(descriptor)).toEqual(bytes(vector.descriptorUploadB64))
    expect(decodeDescriptorUpload(bytes(vector.descriptorUploadB64))).toEqual(descriptor)
    expect(
      encodeDescriptorDelivery({
        relaySessionId: bytes(vector.relaySessionIdB64),
        object: descriptor,
      }),
    ).toEqual(bytes(vector.descriptorDeliveryB64))
    expect(decodeDescriptorDelivery(bytes(vector.descriptorDeliveryB64)).object).toEqual(
      descriptor,
    )
    expect(encodeJoin(init.shareId)).toEqual(bytes(vector.joinB64))
    expect(decodeJoin(bytes(vector.joinB64))).toEqual(init.shareId)
    expect(
      encodeRegistered({
        shareId: init.shareId,
        shareInstance: init.shareInstance,
        descriptorDigest: init.descriptorDigest,
      }),
    ).toEqual(bytes(vector.registeredB64))
    expect(decodeRegistered(bytes(vector.registeredB64)).shareInstance).toEqual(
      init.shareInstance,
    )
    expect(encodeStopped(stopInit.stopId)).toEqual(bytes(vector.stoppedB64))
    expect(decodeStopped(bytes(vector.stoppedB64))).toEqual(stopInit.stopId)
    const opaque = {
      relaySessionId: bytes(vector.opaqueRelaySessionIdB64),
      ciphertext: bytes(vector.opaqueCiphertextB64),
    }
    expect(encodeOpaqueRoute(opaque)).toEqual(bytes(vector.opaqueRouteB64))
    expect(decodeOpaqueRoute(bytes(vector.opaqueRouteB64))).toEqual(opaque)
    const sessionRetired = {
      relaySessionId: bytes(vector.sessionRetiredRelaySessionIdB64),
    }
    expect(encodeSessionRetired(sessionRetired)).toEqual(bytes(vector.sessionRetiredB64))
    expect(decodeSessionRetired(bytes(vector.sessionRetiredB64))).toEqual(sessionRetired)
    const credit = { relaySessionId: opaque.relaySessionId, frames: 2, bytes: 100 }
    expect(encodeSessionCredit(credit)).toEqual(bytes(vector.sessionCreditB64))
    expect(decodeSessionCredit(bytes(vector.sessionCreditB64))).toEqual(credit)
    expect(encodeSessionAdmitted(sessionRetired)).toEqual(bytes(vector.sessionAdmittedB64))
    expect(decodeSessionAdmitted(bytes(vector.sessionAdmittedB64))).toEqual(sessionRetired)
    expect(encodeRelayError({ code: RELAY_ERROR.stopped, retryAfterMilliseconds: 0 })).toEqual(
      bytes(vector.stoppedErrorB64),
    )
    expect(decodeRelayError(bytes(vector.stoppedErrorB64)).code).toBe(RELAY_ERROR.stopped)
    const staleResume = { code: RELAY_ERROR.resumeStale, retryAfterMilliseconds: 0 }
    expect(encodeRelayError(staleResume)).toEqual(bytes(vector.resumeStaleErrorB64))
    expect(decodeRelayError(bytes(vector.resumeStaleErrorB64))).toEqual(staleResume)
    const probeNonce = BigInt(vector.connectionProbeNonce)
    expect(encodeConnectionProbe(probeNonce)).toEqual(bytes(vector.connectionProbeB64))
    expect(decodeConnectionProbe(bytes(vector.connectionProbeB64))).toBe(probeNonce)
    expect(encodeConnectionProbeAck(probeNonce)).toEqual(bytes(vector.connectionProbeAckB64))
    expect(decodeConnectionProbeAck(bytes(vector.connectionProbeAckB64))).toBe(probeNonce)
    const registrationAxes: readonly {
      readonly candidateInit: RegisterInit
      readonly candidateChallenge: Challenge
      readonly candidateRelayIdentity: Uint8Array
    }[] = [
      { candidateInit: { ...init, shareInstance: flip(init.shareInstance) }, candidateChallenge: challenge, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: { ...init, descriptorDigest: flip(init.descriptorDigest) }, candidateChallenge: challenge, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: { ...init, resumeTokenHash: flip(init.resumeTokenHash) }, candidateChallenge: challenge, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: init, candidateChallenge: { ...challenge, id: flip(challenge.id) }, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: init, candidateChallenge: { ...challenge, nonce: flip(challenge.nonce) }, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: init, candidateChallenge: { ...challenge, expiresAtUnixSeconds: challenge.expiresAtUnixSeconds + 1n }, candidateRelayIdentity: endpoint.relayIdentity },
      { candidateInit: init, candidateChallenge: challenge, candidateRelayIdentity: flip(endpoint.relayIdentity) },
    ]
    for (const axis of registrationAxes) {
      const candidate = await registrationProofPreimage(
        axis.candidateInit,
        axis.candidateChallenge,
        axis.candidateRelayIdentity,
      )
      expect(await verifyEd25519(candidate, bytes(vector.signatureB64))).toBe(false)
    }
    const mutatedPKHash = flip(init.pkHash)
    const mutatedRoute = await encodeSuite02CapabilityKey(
      bytes(identity.readSecretB64),
      mutatedPKHash,
    )
    const mutatedKeyPreimage = await registrationProofPreimage(
      { ...init, pkHash: mutatedPKHash, shareId: mutatedRoute.shareIdRaw },
      challenge,
      endpoint.relayIdentity,
    )
    expect(await verifyEd25519(mutatedKeyPreimage, bytes(vector.signatureB64))).toBe(false)
    await expect(
      registrationProofPreimage(
        { ...init, shareId: flip(init.shareId) },
        challenge,
        endpoint.relayIdentity,
      ),
    ).rejects.toThrow()

    const stopAxes: readonly { readonly init: StopInit; readonly challenge: Challenge }[] = [
      { init: { ...stopInit, shareInstance: flip(stopInit.shareInstance) }, challenge: stopChallenge },
      { init: { ...stopInit, relayIdentity: flip(stopInit.relayIdentity) }, challenge: stopChallenge },
      { init: { ...stopInit, stopId: flip(stopInit.stopId) }, challenge: stopChallenge },
      { init: stopInit, challenge: { ...stopChallenge, id: flip(stopChallenge.id) } },
      { init: stopInit, challenge: { ...stopChallenge, nonce: flip(stopChallenge.nonce) } },
      { init: stopInit, challenge: { ...stopChallenge, expiresAtUnixSeconds: stopChallenge.expiresAtUnixSeconds + 1n } },
    ]
    for (const axis of stopAxes) {
      const candidate = await stopProofPreimage(axis.init, axis.challenge)
      expect(await verifyEd25519(candidate, bytes(vector.stopSignatureB64))).toBe(false)
    }
    const mutatedStopKeyPreimage = await stopProofPreimage(
      { ...stopInit, pkHash: mutatedPKHash, shareId: mutatedRoute.shareIdRaw },
      stopChallenge,
    )
    expect(await verifyEd25519(mutatedStopKeyPreimage, bytes(vector.stopSignatureB64))).toBe(false)
    await expect(
      stopProofPreimage({ ...stopInit, shareId: flip(stopInit.shareId) }, stopChallenge),
    ).rejects.toThrow()

    await expect(
      registrationProofPreimage(init, { ...challenge, purpose: CHALLENGE_PURPOSE.resume }, endpoint.relayIdentity),
    ).rejects.toThrow()
    const replayedChallenge = { ...challenge, id: flip(challenge.id) }
    const replayPreimage = await registrationProofPreimage(
      init,
      replayedChallenge,
      endpoint.relayIdentity,
    )
    expect(await verifyEd25519(replayPreimage, bytes(vector.signatureB64))).toBe(false)
    await expect(stopProofPreimage(stopInit, challenge)).rejects.toThrow()
    expect(() => decodeOpaqueRoute(flip(bytes(vector.opaqueRouteB64), 5))).toThrow()
    expect(() => decodeOpaqueRoute(bytes(vector.sessionRetiredB64))).toThrow()
    expect(() => decodeSessionRetired(flip(bytes(vector.sessionRetiredB64), 5))).toThrow()
    expect(() => decodeSessionCredit(flip(bytes(vector.sessionCreditB64), 5))).toThrow()
    expect(() => decodeSessionAdmitted(flip(bytes(vector.sessionAdmittedB64), 5))).toThrow()
    expect(() => decodeSessionCredit(new Uint8Array(24))).toThrow()
    expect(() => decodeSessionAdmitted(new Uint8Array(16))).toThrow()
    for (const [frames, creditBytes] of [[0, 0], [65, 2000], [-1, 100], [1, -1], [1, (4 << 20) + 1], [1.5, 100], [1, 1.5]] as const) {
      expect(() => encodeSessionCredit({ relaySessionId: bytes(vector.opaqueRelaySessionIdB64), frames, bytes: creditBytes })).toThrow()
    }
    expect(() => decodeSessionRetired(bytes(vector.sessionRetiredB64).subarray(0, 15))).toThrow()
    expect(() => decodeSessionRetired(new Uint8Array(16))).toThrow()
    expect(() => encodeSessionRetired({ relaySessionId: new Uint8Array(8) })).toThrow()
    expect(() => encodeOpaqueRoute({ ...opaque, ciphertext: new Uint8Array(65_537) })).toThrow()
    expect(() => encodeOpaqueRoute({ ...opaque, ciphertext: new Uint8Array(0) })).toThrow()
    expect(() => encodeOpaqueRoute({ ...opaque, relaySessionId: new Uint8Array(8) })).toThrow()
    expect(
      decodeOpaqueRoute(
        encodeOpaqueRoute({ ...opaque, ciphertext: new Uint8Array(65_536).fill(1) }),
      ).ciphertext,
    ).toHaveLength(65_536)
    expect(() => encodeRelayError({ code: RELAY_ERROR.stopped, retryAfterMilliseconds: 1 })).toThrow()
  })

  it('matches relay route lifecycle and credit semantics', () => {
    expect(semanticCases.find((candidate) => candidate.name === 'relay-route-lifecycle')).toEqual({
      name: 'relay-route-lifecycle',
      crashGraceSeconds: '60',
      sessionTombstoneSeconds: '60',
      routeBudgetCounts: ['starting', 'live', 'crash-grace'],
      sessionBudgets: {
        global: ['provisional', 'active', 'ended-id-tombstone'],
        'per-share': ['provisional', 'active'],
      },
      sessionAdmissionSeconds: '30',
      sessionAdmissionPhases: ['awaiting_receiver', 'awaiting_sender', 'active'],
      sessionCredit: {
        directions: ['sender-to-receiver', 'receiver-to-sender'],
        maximumAvailableFrames: 64,
        maximumAvailableBytes: 4 << 20,
        deltaFieldsIndependent: true,
        nonzeroDeltaRequired: true,
        senderInitialFrames: 64,
        senderInitialBytes: 4 << 20,
        receiverInitialFrames: 0,
        receiverInitialBytes: 0,
        receiverAllocation: 'fair-shared-destination-capacity',
        opaqueFrameCost: ['one-frame', 'full-encoded-route-bytes'],
        controlConsumesCredit: false,
      },
      stopStoreOutcomes: ['committed', 'definitely-not-committed', 'unknown'],
      explicitStop: [
        'authenticated-vacant-not-found-without-write',
        'per-route-storage-transaction',
        'durable-tombstone-before-ack',
        'exact-participant-cleanup-before-ack',
        'unknown-durability-fail-closed',
        'same-stop-id-resolution',
        'no-crash-grace',
        'reject-same-instance-during-retention',
      ],
      unexpectedDisconnect: [
        'drop-sessions',
        'enter-bounded-crash-grace',
        'immediate-retirement-during-stop-commit',
      ],
      stoppedTombstoneRetention: '24h',
    })
  })

  it('reconstructs independent bidirectional session-credit deltas', () => {
    const vector = named<SessionCreditVector>('bidirectional-relay-session-credit')
    for (const grant of vector.grants) {
      const credit = {
        relaySessionId: bytes(vector.relaySessionIdB64), frames: grant.frames, bytes: grant.bytes,
      }
      expect(encodeSessionCredit(credit), grant.name).toEqual(bytes(grant.encodedB64))
      expect(decodeSessionCredit(bytes(grant.encodedB64)), grant.name).toEqual(credit)
    }
  })

})

describe('suite-02 lane runtime contract', () => {
  it('binds lane accept/reject to every hello axis and consumes one response', async () => {
    const vector = named<LaneVector>('sender-granted-lane-attach')
    const fields = {
      shareInstance: bytes(vector.shareInstanceB64),
      protocolSessionId: bytes(vector.protocolSessionIdB64),
      laneId: vector.attachedLaneId,
      laneEpoch: vector.attachedLaneEpoch,
      grantOperationId: BigInt(vector.grantOperationId),
      attachNonce: bytes(vector.attachNonceB64),
    }
    const trafficKey = bytes(vector.receiverToSenderKeyB64)
    const hello = await encodeLaneHello(fields, trafficKey)
    expect(hello).toEqual(bytes(vector.laneHelloB64))
    expect(await decodeLaneHello(hello, trafficKey)).toEqual(fields)
    expect(await laneAcceptBody(hello, bytes(vector.laneAckBodyB64).subarray(37))).toEqual(
      bytes(vector.laneAckBodyB64),
    )
    const senderPublicKey = bytes(identity.senderPublicKeyB64)
    expect(await verifyLaneAccept(bytes(vector.laneAckB64), hello, createEd25519Verifier(senderPublicKey))).toEqual(
      bytes(vector.laneAckBodyB64).subarray(37),
    )
    const rejection = {
      code: vector.laneRejectCode as typeof LANE_REJECT.admissionLimited,
      retryAfterMilliseconds: vector.laneRejectRetryAfterMilliseconds,
    }
    expect(await laneRejectBody(hello, rejection)).toEqual(bytes(vector.laneRejectBodyB64))
    expect(await verifyLaneReject(bytes(vector.laneRejectB64), hello, createEd25519Verifier(senderPublicKey))).toEqual(
      rejection,
    )

    const axes = [5, 21, 37, 41, 45, 53]
    for (const offset of axes) {
      const hostile = flip(hello, offset)
      await expect(decodeLaneHello(hostile, trafficKey)).rejects.toThrow()
      await expect(verifyLaneAccept(bytes(vector.laneAckB64), hostile, createEd25519Verifier(senderPublicKey))).rejects.toThrow()
      await expect(verifyLaneReject(bytes(vector.laneRejectB64), hostile, createEd25519Verifier(senderPublicKey))).rejects.toThrow()
    }
    await expect(decodeLaneHello(hello, flip(trafficKey))).rejects.toThrow()
    await expect(verifyLaneAccept(flip(bytes(vector.laneAckB64), 53), hello, createEd25519Verifier(senderPublicKey))).rejects.toThrow()
    await expect(verifyLaneReject(flip(bytes(vector.laneRejectB64), 44), hello, createEd25519Verifier(senderPublicKey))).rejects.toThrow()
    await expect(encodeLaneHello({ ...fields, laneId: 0 }, trafficKey)).rejects.toThrow()
    await expect(
      laneRejectBody(hello, { code: LANE_REJECT.stopping, retryAfterMilliseconds: 1 }),
    ).rejects.toThrow()

    const authority = new LaneResponseAuthority(hello, createEd25519Verifier(senderPublicKey))
    await expect(authority.accept(bytes(vector.laneAckB64))).resolves.toEqual(
      bytes(vector.laneAckBodyB64).subarray(37),
    )
    await expect(authority.accept(bytes(vector.laneAckB64))).rejects.toThrow(/consumed/u)
  })
})
