import { describe, expect, it } from 'vitest'
import { decodeSuite02CapabilityKey, encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { capabilityFromInput } from '../../src/application/browser-share/capability-input'
import { ShareAccess } from '../../src/application/browser-share/capability-lifecycle'

async function capabilityInputFingerprint(input: string, pageUrl: string) {
  const access = ShareAccess.fromInput(input, pageUrl)
  try { return await access.fingerprint } finally { access.release() }
}

describe('capability input identity', () => {
  it('recognizes a complete link and its separate key as the same capability', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const pageUrl = 'https://receiver.invalid/?r=https%3A%2F%2Frelay.invalid'
    const link = `https://receiver.invalid/s/${key.shareId}?r=https%3A%2F%2Frelay.invalid#${key.encoded}`
    const expected = await capabilityInputFingerprint(link, pageUrl)
    expect(expected).toBeDefined()
    expect(expected).not.toContain(key.encoded)
    expect(await capabilityInputFingerprint(` #${key.encoded} `, pageUrl)).toBe(expected)
    expect(await capabilityFromInput(key.encoded, pageUrl)).toMatchObject({
      shareId: key.shareId, relays: ['https://relay.invalid'],
    })
  })

  it('normalizes separate key input without relaxing the canonical key decoder', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(255), new Uint8Array(16).fill(2))
    const pageUrl = `https://receiver.invalid/${key.shareId}`
    for (const input of [` # ${key.encoded} `, `\ufeff${key.encoded}\u3000`]) {
      expect((await capabilityFromInput(input, pageUrl)).readSecret).toEqual(key.readSecret)
      await expect(decodeSuite02CapabilityKey(input)).rejects.toThrow()
    }
    for (const input of [
      `prefix#${key.encoded}`,
      `##${key.encoded}`,
      key.encoded.slice(0, 20) + '\r\n' + key.encoded.slice(20),
    ]) {
      await expect(capabilityFromInput(input, pageUrl)).rejects.toThrow()
    }
  })

  it('resolves a pasted short link against its own origin, independently of the portal', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const pageUrl = 'https://portal.invalid/'
    const link = `https://RELAY.invalid:443/app/${key.shareId}?trace=1#${key.encoded}`
    expect((await capabilityFromInput(link, pageUrl)).relays).toEqual(['https://relay.invalid'])
    expect((await capabilityFromInput(key.encoded, pageUrl)).relays).toEqual(['https://portal.invalid'])
    const fingerprint = await capabilityInputFingerprint(link, pageUrl)
    expect(fingerprint).toBeDefined()
    expect(await capabilityInputFingerprint(link, 'https://other-portal.invalid/')).toBe(fingerprint)
    expect(await capabilityInputFingerprint(key.encoded, 'https://relay.invalid/')).toBe(fingerprint)
    expect(await capabilityInputFingerprint(key.encoded, pageUrl)).not.toBe(fingerprint)
  })

  it('reuses the same relay routes across frontends, key removal and trace cleanup', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const portal = 'https://backup.invalid/'
    const original = new URL(`https://share.invalid/${key.shareId}?n=jp1&r=other.invalid&r=-&trace=1#${key.encoded}`)
    const fingerprint = await capabilityInputFingerprint(original.href, portal)
    expect(fingerprint).toBeDefined()
    expect((await capabilityFromInput(original.href, portal)).relays).toEqual(['https://other.invalid', 'https://share.invalid'])

    original.hash = ''
    original.searchParams.delete('trace')
    expect(await capabilityInputFingerprint(key.encoded, original.href)).toBe(fingerprint)
    for (const relay of ['share.invalid', 'SHARE.invalid:443', 'wss://share.invalid/']) {
      const alternate = `${portal}${key.shareId}?n=jp1&r=other.invalid&r=${encodeURIComponent(relay)}#${key.encoded}`
      expect(await capabilityInputFingerprint(alternate, portal)).toBe(fingerprint)
    }
  })

  it('keeps admission query bytes, relay priority, service paths and aliases distinct', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const fingerprint = (query: string) => capabilityInputFingerprint(key.encoded, `https://share.invalid/?${query}`)
    const relay = encodeURIComponent('https://relay.invalid?token=A%2B')
    const expected = await fingerprint(`n=jp1&r=-&r=${relay}`)
    expect(expected).toBeDefined()
    for (const different of [
      `n=jp1&r=-&r=${encodeURIComponent('https://relay.invalid?token=A+')}`,
      `n=jp1&r=${relay}&r=-`,
      `n=jp1&r=share.invalid/app&r=${relay}`,
      `n=sg1&r=-&r=${relay}`,
    ]) {
      const actual = await fingerprint(different)
      expect(actual).toBeDefined()
      expect(actual).not.toBe(expected)
    }
  })

  it('preserves explicit relay selection and rejects an empty hint instead of defaulting', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const pageUrl = 'https://portal.invalid/'
    const link = `https://relay.invalid/${key.shareId}?r=&trace=1#${key.encoded}`
    await expect(capabilityFromInput(link, pageUrl)).rejects.toThrow('Invalid relay hints')
    expect(await capabilityInputFingerprint(link, pageUrl)).toBeUndefined()
    expect(await capabilityInputFingerprint(key.encoded, `${pageUrl}?r=`)).toBeUndefined()
  })

  it('distinguishes read credentials and relay routes, and never accepts a mismatched URL route', async () => {
    const first = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
    const second = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(3), new Uint8Array(16).fill(2))
    const pageUrl = 'https://receiver.invalid/'
    const expected = await capabilityInputFingerprint(first.encoded, pageUrl)
    expect(await capabilityInputFingerprint(second.encoded, pageUrl)).not.toBe(expected)
    expect(await capabilityInputFingerprint(first.encoded, `${pageUrl}?r=https://other.invalid`)).not.toBe(expected)
    expect(await capabilityInputFingerprint(`${pageUrl}s/invalid#${first.encoded}`, pageUrl)).toBeUndefined()
    expect(await capabilityInputFingerprint('invalid-key', pageUrl)).toBeUndefined()
    await expect(capabilityFromInput(first.encoded, 'invalid-url')).rejects.toThrow()
  })
})
