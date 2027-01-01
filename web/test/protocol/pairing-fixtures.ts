import { createCipheriv, createHmac, hkdfSync, randomBytes } from 'node:crypto'

import { b64ToBytes, loadVectorFile } from '../vectors'

const bytes = (hex: string) => Uint8Array.from(Buffer.from(hex, 'hex'))
const { cases } = loadVectorFile(new URL('../../../core/testvectors/pairing-derive.json', import.meta.url))
export const vector = cases.find(v => v.name === 'leading-zero-scalar')!

// Mirror Go's TestExchangeKnownAnswer and TestDeliveryKnownAnswer pending profile review.
export const bigEndian = bytes(String(vector.wBigEndian))
export const scalar = () => bigEndian.slice().reverse()
export const x = () => bytes('0201' + '00'.repeat(30))
export const pointB = bytes('f01b1920c65b001224457a110bf598fd24a9cfc9013afacbcb751605bb873e72')
export const proofB = bytes('098f2c0d723eb01473acbffd7c85212565245caceed8b6a7c16e51ad9cdf81bd')
export const expectedKe = bytes('13a5f12891deb61ed77780fd12bbce59')
export const sealed = bytes(
  '000102030405060708090a0b6c3b6cdc868a0a3d65a1f40bcbe4484b8fbbbf31f9affdbe08c5a22b89cc9aff9c270def' +
  '05bf065fb7e42526e9023366d72dcb704e2b7e79275cf6c8de33ecbccc7e401c982680b87bc64643bbc3fbd6a1a1933dff7fd6',
)
export const receiptKey = bytes('9390f073154b659eddbf6efee68e6dba9bdccbd1fde18edec282fecb670a1511')
export const expectedReceipt = bytes('fb1ab8994b5471d76e58494a6e4d64d1038206e58c692cb73fd896b75f2b3ed3')
export const recovery = bytes('8706d7819733136ee98ac017f9a15fcc5e52dbe678258bd8acb4fdd7a1286959')
export const expectedRequest = bytes('000000014fd9ec1c1a0812899fddeb38152926c6d876f1154522e48ff4be83fdbf3a5ae0')

const identity = loadVectorFile(new URL('../../../core/testvectors/v2-identity.json', import.meta.url)).cases[0]!
const links = identity.links as {
  name: string, portableB64: string, url: string, dialEndpoints: string[], nodeAliases: string[]
}[]

export function portable(name: string) {
  const link = links.find(v => v.name === name)!
  return { ...link, shareId: identity.shareId, bytes: b64ToBytes(link.portableB64) }
}

// Independent sender for fresh browser exchanges and authenticated invalid plaintexts.
export function seal(ke: Uint8Array, cB: Uint8Array, plain: Uint8Array) {
  const key = hkdfSync('sha256', ke, cB, 'windshare/pairing/v1/delivery', 32)
  const nonce = randomBytes(12)
  const cipher = createCipheriv('aes-256-gcm', Buffer.from(key), nonce)
  cipher.setAAD(cB)
  return Uint8Array.from(Buffer.concat([cB, nonce, cipher.update(plain), cipher.final(), cipher.getAuthTag()]))
}

export function senderReceipt(ke: Uint8Array, cB: Uint8Array, frame: Uint8Array) {
  const material = hkdfSync('sha256', ke, cB, 'windshare/pairing/v1/delivery', 64)
  const key = new Uint8Array(material, 32)
  return createHmac('sha256', key).update('windshare/pairing/v1/receipt\0').update(frame).digest()
}

export function senderRecoveryRequest(ke: Uint8Array, cB: Uint8Array, number: number) {
  const material = hkdfSync('sha256', ke, cB, 'windshare/pairing/v1/delivery', 96)
  const counter = Buffer.alloc(4)
  counter.writeUInt32BE(number)
  const mac = createHmac('sha256', new Uint8Array(material, 64))
    .update('windshare/pairing/v1/recovery\0').update(cB).update(counter).digest()
  return Uint8Array.from(Buffer.concat([counter, mac]))
}
