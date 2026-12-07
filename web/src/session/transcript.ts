import { SESSION_WIRE_VERSION } from './version'
import type { Ed25519Verifier } from '../crypto/ed25519'
import { concatBytes, copyBytes, equalBytes } from '../crypto/bytes'
import {
  createX25519KeyAgreement,
  type X25519KeyAgreement,
} from '../crypto/curve25519'
import { sha256 } from '../crypto/digest'
import { deriveSuite02SessionAuthKey } from '../crypto/suite02-key-derivation'
import { type CryptoRuntime, defaultCryptoRuntime } from '../crypto/webcrypto'
import type { ShareDescriptor } from '../catalog/records'

export const CLIENT_HELLO_BYTES = 134
export const SERVER_HELLO_HEADER_BYTES = 177
export const CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD = 1 << 0
export const MAX_HANDSHAKE_ROOT_PRELOAD_BYTES = 16 << 10
export const HANDSHAKE_NONCE_BYTES = 32
export const TRAFFIC_KEY_BYTES = 32

const SERVER_HELLO_BODY_BYTES = SERVER_HELLO_HEADER_BYTES - 64
const HANDSHAKE_ROOT_PRELOAD_TAG_BYTES = 16
const MAX_HANDSHAKE_ROOT_PRELOAD_CIPHERTEXT_BYTES =
  MAX_HANDSHAKE_ROOT_PRELOAD_BYTES + HANDSHAKE_ROOT_PRELOAD_TAG_BYTES
const HANDSHAKE_ROOT_PRELOAD_NONCE = new Uint8Array(12)

const TEXT_ENCODER = new TextEncoder()
const CLIENT_HELLO_MAGIC = TEXT_ENCODER.encode('WS2C')
const SERVER_HELLO_MAGIC = TEXT_ENCODER.encode('WS2S')
const CLIENT_HELLO_DOMAIN = TEXT_ENCODER.encode('windshare/v2 client-hello\0')
const SERVER_HELLO_DOMAIN = TEXT_ENCODER.encode('windshare/v2 server-hello\0')
const PROTOCOL_SESSION_DOMAIN = TEXT_ENCODER.encode('windshare/v2 protocol-session\0')
const HANDSHAKE_LABEL = 'windshare/v2 handshake'
const HANDSHAKE_ROOT_CATALOG_LABEL = 'windshare/v2 handshake/root-catalog'
const HANDSHAKE_ROOT_CATALOG_AAD_DOMAIN = TEXT_ENCODER.encode('windshare/v2 handshake/root-catalog\0')
const RECEIVER_TRAFFIC_LABEL = 'windshare/v2 traffic/receiver-to-sender'
const SENDER_TRAFFIC_LABEL = 'windshare/v2 traffic/sender-to-receiver'
const EMPTY_SALT = new Uint8Array(0)

export interface AcceptedServerHello {
  readonly keys: SessionKeys
  readonly preloadedRootCatalog?: Uint8Array<ArrayBuffer>
  readonly rootPreloadCiphertextBytes: number
}

export interface ReceiverHandshake {
  readonly clientHello: Uint8Array<ArrayBuffer>
  readonly receiverInstanceId: Uint8Array<ArrayBuffer>
  acceptServerHello(encoded: Uint8Array): Promise<AcceptedServerHello>
  discard(): void
}

export interface AuthenticatedHandshakeIdentity {
  readonly protocolSessionId: Uint8Array<ArrayBuffer>
  readonly initialLaneId: number
  readonly initialLaneEpoch: 0
}

export interface SessionKeys extends AuthenticatedHandshakeIdentity {
  readonly transcriptHash: Uint8Array<ArrayBuffer>
  readonly receiverToSenderKey: Uint8Array<ArrayBuffer>
  readonly senderToReceiverKey: Uint8Array<ArrayBuffer>
}

export interface ReceiverHandshakeOptions {
  readonly descriptor: ShareDescriptor
  readonly readSecret: Uint8Array
  readonly requestRootPreload?: boolean
  readonly randomBytes?: (length: number) => Uint8Array
  readonly runtime?: CryptoRuntime
}

export type TranscriptErrorCode =
  | 'unsolicited_root_preload'
  | 'invalid_root_preload_length'
  | 'root_preload_auth_failed'
  | 'root_preload_catalog_invalid'

export interface TranscriptErrorOptions extends ErrorOptions {
  readonly code?: TranscriptErrorCode
  readonly ciphertextBytes?: number
  readonly sessionIdentity?: AuthenticatedHandshakeIdentity
}

export class TranscriptError extends Error {
  readonly code?: TranscriptErrorCode
  readonly ciphertextBytes?: number
  readonly sessionIdentity?: AuthenticatedHandshakeIdentity

  constructor(message: string, options?: TranscriptErrorOptions) {
    super(message, options)
    this.name = 'TranscriptError'
    if (options?.code !== undefined) this.code = options.code
    if (options?.ciphertextBytes !== undefined) this.ciphertextBytes = options.ciphertextBytes
    if (options?.sessionIdentity !== undefined) {
      this.sessionIdentity = Object.freeze({
        protocolSessionId: options.sessionIdentity.protocolSessionId.slice(),
        initialLaneId: options.sessionIdentity.initialLaneId,
        initialLaneEpoch: options.sessionIdentity.initialLaneEpoch,
      })
    }
  }
}

export async function createReceiverHandshake(
  options: ReceiverHandshakeOptions,
): Promise<ReceiverHandshake> {
  const runtime = options.runtime ?? defaultCryptoRuntime()
  const randomBytes = options.randomBytes ?? secureRandomBytes
  const receiverInstanceId = nonzeroRandom(randomBytes, 16, 'receiver instance ID')
  const receiverNonce = nonzeroRandom(randomBytes, HANDSHAKE_NONCE_BYTES, 'receiver nonce')
  const sessionAuthKey = await deriveSuite02SessionAuthKey(
    options.readSecret,
    options.descriptor.shareInstance,
    runtime,
  )
  let keyAgreement: X25519KeyAgreement
  try {
    keyAgreement = await createX25519KeyAgreement({
      runtime,
      ...(options.randomBytes === undefined ? {} : { randomBytes: options.randomBytes }),
    })
  } catch (cause) {
    sessionAuthKey.fill(0)
    throw new TranscriptError('X25519 key agreement is unavailable for suite-02', { cause })
  }
  const receiverPublic = keyAgreement.publicKey
  const requestRootPreload = options.requestRootPreload === true
  const clientHelloFlags = requestRootPreload ? CLIENT_HELLO_FLAG_REQUEST_ROOT_PRELOAD : 0
  let clientHello: Uint8Array<ArrayBuffer>
  try {
    const body = concatBytes([
      CLIENT_HELLO_MAGIC,
      Uint8Array.of(SESSION_WIRE_VERSION, clientHelloFlags),
      options.descriptor.shareInstance,
      receiverInstanceId,
      receiverNonce,
      receiverPublic,
    ])
    const proof = await hmacSha256(
      sessionAuthKey,
      concatBytes([CLIENT_HELLO_DOMAIN, await sha256(body, runtime)]),
      runtime,
    )
    clientHello = concatBytes([body, proof])
    if (clientHello.byteLength !== CLIENT_HELLO_BYTES) {
      throw new TranscriptError('ClientHello construction violated the frozen width')
    }
  } catch (error) {
    keyAgreement.destroy()
    sessionAuthKey.fill(0)
    throw error
  }
  let consumed = false
  return Object.freeze({
    clientHello,
    receiverInstanceId,
    discard: () => {
      consumed = true
      keyAgreement.destroy()
      sessionAuthKey.fill(0)
    },
    acceptServerHello: async (encoded: Uint8Array) => {
      if (consumed) throw new TranscriptError('ServerHello authority is already consumed')
      consumed = true
      try {
        return await acceptServerHello(
          encoded,
          clientHello,
          requestRootPreload,
          keyAgreement,
          sessionAuthKey,
          options.descriptor.shareInstance,
          options.descriptor.sender,
          runtime,
        )
      } finally {
        keyAgreement.destroy()
        sessionAuthKey.fill(0)
      }
    },
  })
}

async function acceptServerHello(
  encoded: Uint8Array,
  clientHello: Uint8Array,
  requestRootPreload: boolean,
  keyAgreement: X25519KeyAgreement,
  sessionAuthKey: Uint8Array,
  shareInstance: Uint8Array,
  sender: Ed25519Verifier,
  runtime: CryptoRuntime,
): Promise<AcceptedServerHello> {
  if (
    encoded.byteLength < 5 ||
    !equalBytes(encoded.subarray(0, 4), SERVER_HELLO_MAGIC)
  ) {
    throw new TranscriptError('ServerHello has an invalid header or length')
  }
  if (encoded[4] !== SESSION_WIRE_VERSION) {
    throw new TranscriptError('ServerHello wire version is unsupported')
  }
  if (encoded.byteLength < SERVER_HELLO_HEADER_BYTES) {
    throw new TranscriptError('ServerHello has an invalid header or length')
  }
  const body = encoded.subarray(0, SERVER_HELLO_BODY_BYTES)
  // Verify ClientHello binding before signature and preload checks so stale or
  // mismatched frames fail cheaply without emitting misleading preload rejections.
  const clientDigest = await sha256(clientHello, runtime)
  if (!equalBytes(body.subarray(5, 37), clientDigest)) {
    throw new TranscriptError('ServerHello is bound to another ClientHello')
  }
  // Authenticate the fixed signed header before evaluating sender-signed preload
  // framing or opt-in policy so tampered headers fail signature verification and
  // genuine preload rejections carry authenticated session correlation.
  const signaturePreimage = concatBytes([SERVER_HELLO_DOMAIN, await sha256(body, runtime)])
  let signatureValid: boolean
  try {
    signatureValid = await sender.verify(
      signaturePreimage,
      encoded.subarray(body.length, SERVER_HELLO_HEADER_BYTES),
    )
  } catch (cause) {
    throw new TranscriptError('Unable to verify ServerHello signature', { cause })
  }
  if (!signatureValid) throw new TranscriptError('ServerHello sender signature is invalid')
  const view = new DataView(body.buffer, body.byteOffset, body.byteLength)
  const initialLaneId = view.getUint32(101, false)
  const initialLaneEpoch = view.getUint32(105, false)
  if (initialLaneId === 0 || initialLaneEpoch !== 0) {
    throw new TranscriptError('ServerHello initial lane identity is invalid')
  }
  const signedHeader = encoded.subarray(0, SERVER_HELLO_HEADER_BYTES)
  const transcriptHash = await sha256(concatBytes([clientHello, signedHeader]), runtime)
  const protocolSessionId = (await sha256(
    concatBytes([PROTOCOL_SESSION_DOMAIN, transcriptHash]),
    runtime,
  )).slice(0, 16)
  const sessionIdentity: AuthenticatedHandshakeIdentity = Object.freeze({
    protocolSessionId,
    initialLaneId,
    initialLaneEpoch: 0,
  })
  const rootPreloadLength = view.getUint32(109, false)
  // Validate preload framing before opt-in policy to stay identical to Go
  // ParseServerHello when a signed header carries a truncated or invalid length.
  if (
    (rootPreloadLength !== 0 &&
      (rootPreloadLength <= HANDSHAKE_ROOT_PRELOAD_TAG_BYTES ||
        rootPreloadLength > MAX_HANDSHAKE_ROOT_PRELOAD_CIPHERTEXT_BYTES)) ||
    encoded.byteLength !== SERVER_HELLO_HEADER_BYTES + rootPreloadLength
  ) {
    throw new TranscriptError('ServerHello root preload length is invalid', {
      code: 'invalid_root_preload_length',
      sessionIdentity,
    })
  }
  if (rootPreloadLength !== 0 && !requestRootPreload) {
    throw new TranscriptError('ServerHello carried an unsolicited root preload', {
      code: 'unsolicited_root_preload',
      ciphertextBytes: rootPreloadLength,
      sessionIdentity,
    })
  }
  const senderPublicBytes = body.slice(69, 101)
  let shared: Uint8Array<ArrayBuffer>
  try {
    shared = await keyAgreement.deriveSharedSecret(senderPublicBytes)
  } catch (cause) {
    throw new TranscriptError('X25519 session agreement failed', { cause })
  }
  let handshakeSecret: Uint8Array<ArrayBuffer> | undefined
  let receiverToSenderKey: Uint8Array<ArrayBuffer> | undefined
  let senderToReceiverKey: Uint8Array<ArrayBuffer> | undefined
  try {
    handshakeSecret = await hkdf(
      shared,
      sessionAuthKey,
      domainInfo(HANDSHAKE_LABEL, transcriptHash),
      runtime,
    )
    receiverToSenderKey = await hkdf(
      handshakeSecret,
      EMPTY_SALT,
      domainInfo(RECEIVER_TRAFFIC_LABEL, transcriptHash),
      runtime,
    )
    senderToReceiverKey = await hkdf(
      handshakeSecret,
      EMPTY_SALT,
      domainInfo(SENDER_TRAFFIC_LABEL, transcriptHash),
      runtime,
    )
    const preloadedRootCatalog = rootPreloadLength === 0
      ? undefined
      : await openHandshakeRootPreload(
          handshakeSecret,
          shareInstance,
          sessionIdentity,
          transcriptHash,
          encoded.subarray(SERVER_HELLO_HEADER_BYTES),
          runtime,
        )
    const keys: SessionKeys = Object.freeze({
      protocolSessionId,
      transcriptHash,
      receiverToSenderKey,
      senderToReceiverKey,
      initialLaneId,
      initialLaneEpoch: 0,
    })
    return Object.freeze({
      keys,
      rootPreloadCiphertextBytes: rootPreloadLength,
      ...(preloadedRootCatalog === undefined ? {} : { preloadedRootCatalog }),
    })
  } catch (error) {
    receiverToSenderKey?.fill(0)
    senderToReceiverKey?.fill(0)
    throw error
  } finally {
    shared.fill(0)
    handshakeSecret?.fill(0)
  }
}

async function openHandshakeRootPreload(
  handshakeSecret: Uint8Array,
  shareInstance: Uint8Array,
  sessionIdentity: AuthenticatedHandshakeIdentity,
  transcriptHash: Uint8Array,
  ciphertext: Uint8Array,
  runtime: CryptoRuntime,
): Promise<Uint8Array<ArrayBuffer>> {
  const rootKeyBytes = await hkdf(
    handshakeSecret,
    EMPTY_SALT,
    domainInfo(HANDSHAKE_ROOT_CATALOG_LABEL, transcriptHash),
    runtime,
  )
  try {
    const lengthBytes = new Uint8Array(4)
    new DataView(lengthBytes.buffer).setUint32(0, ciphertext.byteLength, false)
    const aad = concatBytes([
      HANDSHAKE_ROOT_CATALOG_AAD_DOMAIN,
      Uint8Array.of(SESSION_WIRE_VERSION),
      shareInstance,
      sessionIdentity.protocolSessionId,
      lengthBytes,
    ])
    const key = await runtime.subtle.importKey(
      'raw',
      copyBytes(rootKeyBytes),
      { name: 'AES-GCM' },
      false,
      ['decrypt'],
    )
    const plaintext = await runtime.subtle.decrypt(
      { name: 'AES-GCM', iv: HANDSHAKE_ROOT_PRELOAD_NONCE, additionalData: aad },
      key,
      copyBytes(ciphertext),
    )
    return new Uint8Array(plaintext)
  } catch (cause) {
    throw new TranscriptError('ServerHello root preload authentication failed', {
      cause,
      code: 'root_preload_auth_failed',
      ciphertextBytes: ciphertext.byteLength,
      sessionIdentity,
    })
  } finally {
    rootKeyBytes.fill(0)
  }
}

async function hkdf(
  secret: Uint8Array,
  salt: Uint8Array,
  info: Uint8Array,
  runtime: CryptoRuntime,
): Promise<Uint8Array<ArrayBuffer>> {
  const material = await runtime.subtle.importKey('raw', copyBytes(secret), 'HKDF', false, ['deriveBits'])
  const result = await runtime.subtle.deriveBits(
    { name: 'HKDF', hash: 'SHA-256', salt: copyBytes(salt), info: copyBytes(info) },
    material,
    TRAFFIC_KEY_BYTES * 8,
  )
  return new Uint8Array(result)
}

async function hmacSha256(
  keyBytes: Uint8Array,
  input: Uint8Array,
  runtime: CryptoRuntime,
): Promise<Uint8Array<ArrayBuffer>> {
  const key = await runtime.subtle.importKey(
    'raw',
    copyBytes(keyBytes),
    { name: 'HMAC', hash: 'SHA-256' },
    false,
    ['sign'],
  )
  return new Uint8Array(await runtime.subtle.sign('HMAC', key, copyBytes(input)))
}


function domainInfo(label: string, context: Uint8Array): Uint8Array<ArrayBuffer> {
  return concatBytes([TEXT_ENCODER.encode(label), Uint8Array.of(0), context])
}

function secureRandomBytes(length: number): Uint8Array<ArrayBuffer> {
  const output = new Uint8Array(length)
  globalThis.crypto.getRandomValues(output)
  return output
}

function nonzeroRandom(
  source: (length: number) => Uint8Array,
  length: number,
  label: string,
): Uint8Array<ArrayBuffer> {
  for (let attempt = 0; attempt < 4; attempt += 1) {
    const value = source(length)
    if (value.byteLength === length && value.some((item) => item !== 0)) return value.slice()
  }
  throw new TranscriptError(`${label} source did not produce a valid identity`)
}
