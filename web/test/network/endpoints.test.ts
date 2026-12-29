import { expect, expectTypeOf, it } from 'vitest'
import { resolveLinkRelays } from '../../src/application/network/resolve'
import { encodeSuite02CapabilityKey, parseSuite02CapabilityLink } from '../../src/crypto/suite02-link'
import { canonicalICEHost, canonicalSTUN, STUNTarget } from '../../src/network/contracts/stun-endpoint'
import { strictJSON, timestamp } from '../../src/network/contracts/strict-json'

it('requires a constructed STUN target even when all public fields are copied', () => {
  const target = new STUNTarget('stun:example.com:3478')
  expectTypeOf({ ...target }).not.toExtend<STUNTarget>()
})

it('keeps ports out of ICE hostnames even when URL parsing would erase them', () => {
  for (const raw of [
    'relay.example:', 'relay.example:0', 'relay.example:443', '192.0.2.1:3478',
    '[2001:db8::1]:443', '[::ffff:192.0.2.1]:3478',
  ]) expect(() => canonicalICEHost(raw), raw).toThrow(TypeError)
  expect(canonicalICEHost('[2001:db8::1]')).toBe('[2001:db8::1]')
  expect(() => canonicalSTUN('stun:relay.example:443:3478')).toThrow(TypeError)
})

it('rejects STUN credentials, numeric aliases and non-UDP transports', () => {
  for (const raw of ['stun:127.1:3478', 'stun:2130706433:3478', 'turn:host:3478', 'stun:user@host:3478', 'stun:host:0',
    'stun:host:65536', 'stun:host_name:3478', 'stun:host:3478?transport=tcp', 'stun:%68ost:3478', 'stun:host\\other:3478']) expect(() => canonicalSTUN(raw)).toThrow()
  expect(canonicalSTUN('stun:STUN.Example:03478')).toBe('stun:stun.example:3478')
  expect(canonicalSTUN('stun:[2001:db8:0:0::1]:3478')).toBe('stun:[2001:db8::1]:3478')
  expect(canonicalSTUN('stun:[::ffff:192.0.2.1]:3478')).toBe('stun:192.0.2.1:3478')
  expect(canonicalSTUN('stun:１９２。０。２。１:3478')).toBe('stun:192.0.2.1:3478')
  expect(() => canonicalSTUN('stun:１２７。１:3478')).toThrow(TypeError)
})
it('rejects malformed STUN authorities before URL parsing can silently discard input', () => {
  for (const raw of [
    'stun:[name@[::1]:3478',
    'stun:[name@[::ffff:192.0.2.1]:3478',
    'stun:host.test\u0001:3478',
  ]) expect(() => canonicalSTUN(raw), raw).toThrow()
})
it('bounds JSON nesting and distinguishes escaped duplicate names from string content', () => {
  expect(() => strictJSON('{"name":1,"\\u006eame":2}')).toThrow()
  expect(() => strictJSON('['.repeat(17) + '0' + ']'.repeat(17))).toThrow()
  expect(strictJSON('{"name":"x\\":{","nested":{"name":2}}')).toEqual({ name: 'x":{', nested: { name: 2 } })
  for (const raw of ['{', '{"a":1,}', '{"a":"unterminated}', '{}{}']) expect(() => strictJSON(raw)).toThrow()
  expect(() => timestamp('2026-02-30T00:00:00Z')).toThrow()
  expect(() => timestamp('2026-01-01T24:00:00Z')).toThrow()
})

it('keeps independent relay routes and deduplicates equivalent internationalized hosts in a share link', async () => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
  const link = new URL(`https://front.example/${key.shareId}#${key.encoded}`)
  const escaped = 'https://m%C3%BCnchen.de/base?token=a%20b'
  for (const hint of ['first.example', escaped, 'https://xn--mnchen-3ya.de/base', '192。0。2。1', '192.0.2.1']) {
    link.searchParams.append('r', hint)
  }
  const capability = await parseSuite02CapabilityLink(link.href)
  expect(resolveLinkRelays(capability).bases).toEqual(['https://first.example', escaped, 'https://192。0。2。1'])
})

it('classifies a malformed relay hint as an invalid link before starting a connection', async () => {
  const key = await encodeSuite02CapabilityKey(new Uint8Array(16).fill(1), new Uint8Array(16).fill(2))
  const capability = { ...key, relays: ['https://127.1?token=private'], nodeAliases: [] }
  expect(() => resolveLinkRelays(capability)).toThrow(expect.objectContaining({ code: 'malformed-link' }))
})
