import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'
import release from '../../deploy/network/release.json'
import { BuiltinNetwork } from '../src/application/network/builtin'
import { CandidateBudget } from '../src/connectivity/ice-policy/candidates'
import { ICEEndpointPool, MAXIMUM_CATALOG_ENDPOINTS, selectAttemptProfile, type ICEEndpoint, type SelectionRequest } from '../src/connectivity/ice-policy/endpoints'
import { ICEFactStore } from '../src/connectivity/ice-policy/facts'
import {
 CLOUDFLARE_STUN_SERVER,
 DIRECTORY_CANARY_STUN_PRIORITY,
 DIRECTORY_DRAINING_STUN_PRIORITY,
 DIRECTORY_NODE_STUN_PRIORITY,
 DIRECTORY_PUBLIC_STUN_PRIORITY,
 EXISTING_DEFAULT_STUN_SERVER,
 FALLBACK_STUN_PRIORITY,
 defaultICEEndpointPool,
 directoryICEEndpointPool,
} from '../src/connectivity/ice-policy/defaults'
import { verifyDirectory, type NetworkSnapshot } from '../src/network/contracts/node-directory'
import { canonicalSTUN, STUNTarget } from '../src/network/contracts/stun-endpoint'
import { MemoryDirectoryCache } from '../src/network/directory-cache'

const request: SelectionRequest = {
 networkGenerationID: 'network', waveID: 'wave', sequence: 1, nowMs: 100_000,
 usedURLs: [], ipv4: true, ipv6: true,
}
function pool(): ICEEndpointPool {
 return new ICEEndpointPool(Array.from({ length: 6 }, (_, i): ICEEndpoint => ({
  id: String(i), url: 'stun:node' + i + '.test:3478', region: String(i % 2), failureDomain: String(i),
  provider: '', family: 'any', trust: 'reviewed', priority: 6 - i, enabled: true,
 })))
}
describe('trusted ICE policy', () => {
 it('uses distinct bounded profiles and immutable snapshots', () => {
  const directory = pool()
  const first = selectAttemptProfile(directory, request)
  const vector = JSON.parse(readFileSync(new URL('../../testdata/ice-policy/selection.json', import.meta.url), 'utf8')) as { endpointIDs: string[]; profileID: string }
  expect(first.endpointIDs).toEqual(vector.endpointIDs)
  expect(first.id).toBe(vector.profileID)
  expect(Object.isFrozen(first.urls)).toBe(true)
  const second = selectAttemptProfile(directory, { ...request, sequence: 2, usedURLs: first.urls, usedFailureDomains: first.failureDomains })
  expect(second.endpointIDs).toEqual(['2', '3'])
  expect(selectAttemptProfile(directory, { ...request, usedURLs: [...first.urls, ...second.urls] }).urls).toEqual([])
  const defaults = selectAttemptProfile(defaultICEEndpointPool(), request)
  expect(defaults.urls).toHaveLength(2)
  expect(new Set(defaults.failureDomains).size).toBe(2)
 })
 it('attributes only known endpoint failures and clears network facts', () => {
  const directory = pool()
  const first = selectAttemptProfile(directory, request)
  const facts = new ICEFactStore('network')
  expect(facts.recordEndpointFailure(first, 'unknown', request.nowMs)).toBe(false)
  expect(facts.recordEndpointFailure(first, first.urls[0]!, request.nowMs)).toBe(true)
  facts.recordProfile(first, true, request.nowMs)
  expect(selectAttemptProfile(directory, request, facts.snapshot()).endpointIDs[0]).toBe('1')
  facts.setGeneration('next')
  expect(facts.snapshot().endpoints).toEqual([])
  expect(facts.snapshot().profiles).toEqual([])
  expect(facts.recordEndpointFailure(first, first.urls[0]!, request.nowMs)).toBe(false)
  expect(selectAttemptProfile(directory, request, facts.snapshot()).endpointIDs[0]).toBe('0')
 })
 it('rejects untrusted or malformed enabled endpoints without networking', () => {
  const base = pool().endpoints[0]!
  for (const url of ['turn:node:3478', 'stun:node', 'stun:user@node:3478', 'stun:node:0', 'stun:node:65536']) {
   expect(() => new ICEEndpointPool([{ ...base, url }])).toThrow()
  }
  expect(() => new ICEEndpointPool([{ ...base, trust: 'unreviewed' }])).toThrow()
  expect(() => new ICEEndpointPool([base, base])).toThrow()
  expect(selectAttemptProfile(new ICEEndpointPool([{ ...base, enabled: false }]), request).urls).toEqual([])
 })
 it('shares Go candidate vectors and preserves late paths under host flood', () => {
  const vectors = JSON.parse(readFileSync(new URL('../../testdata/ice-policy/candidates.json', import.meta.url), 'utf8')) as { candidate: string; class: string; reason: string }[]
  const budget = new CandidateBudget()
  for (const vector of vectors) expect(budget.accept(vector.candidate)).toEqual({
   accepted: vector.reason === 'accepted', reason: vector.reason, candidateClass: vector.class,
  })
  const flood = new CandidateBudget(12)
  for (let i = 0; i < 4; i++) expect(flood.accept('candidate:1 1 udp 100 192.168.1.2 ' + (5000 + i) + ' typ host').accepted).toBe(true)
  expect(flood.accept('candidate:1 1 udp 100 192.168.1.2 5010 typ host').reason).toBe('reserved')
  expect(flood.accept('candidate:2 1 udp 100 2001:db8::1 5000 typ host').accepted).toBe(true)
  expect(flood.accept('candidate:3 1 udp 100 192.0.2.1 5000 typ srflx').accepted).toBe(true)
  expect(flood.accept('candidate:4 1 tcp 100 192.0.2.1 5000 typ host tcptype passive').accepted).toBe(true)
  expect(flood.accept('candidate:5 1 udp 100 fd00::1 5000 typ host').accepted).toBe(true)
  expect(flood.acceptMapped('candidate:6 1 udp 100 192.0.2.55 6000 typ srflx')).toEqual({
   accepted: true, reason: 'accepted', candidateClass: 'mapped',
  })
 })
 it('classifies short-hextet IPv6 addresses outside fc00::/7 and fe80::/10 as ipv6 rather than lan', () => {
  const budget = new CandidateBudget(12)
  // Fill non-LAN IPv6 host slots with short leading hextets (0fc0::1, 00fd::1, 0fe8::1, 0feb::1).
  const nonLocalCandidates = [
   'candidate:1 1 udp 100 fc0::1 5000 typ host',
   'candidate:2 1 udp 100 fd::1 5000 typ host',
   'candidate:3 1 udp 100 fe8::1 5000 typ host',
   'candidate:4 1 udp 100 feb::1 5000 typ host',
  ]
  for (const [index, candidate] of nonLocalCandidates.entries()) {
   const decision = budget.accept(candidate)
   expect(decision.candidateClass).toBe('ipv6')
   expect(decision.reason).toBe(index < 2 ? 'accepted' : 'reserved')
  }
  // Real RFC 4193 ULA and RFC 4291 link-local addresses still hold their lan reserve.
  expect(budget.accept('candidate:5 1 udp 100 fc00::1 5000 typ host')).toEqual({
   accepted: true, reason: 'accepted', candidateClass: 'lan',
  })
  expect(budget.accept('candidate:6 1 udp 100 fe80::1 5000 typ host')).toEqual({
   accepted: true, reason: 'accepted', candidateClass: 'lan',
  })
  expect(budget.accept('candidate:7 1 udp 100 febf::1 5000 typ host')).toEqual({
   accepted: false, reason: 'reserved', candidateClass: 'lan',
  })
 })
 it('keeps the public STUN candidate catalog canonical, unreviewed, and inactive', () => {
  const entries = JSON.parse(readFileSync(new URL('../../deploy/network/public-stun-candidates.json', import.meta.url), 'utf8')) as ICEEndpoint[]
  expect(entries.length).toBeGreaterThan(0)
  const candidatePool = new ICEEndpointPool(entries)
  const urls = new Set<string>()
  for (const entry of entries) {
   expect(canonicalSTUN(entry.url)).toBe(entry.url)
   expect(urls.has(entry.url)).toBe(false)
   urls.add(entry.url)
   expect(entry.trust).toBe('unreviewed')
   expect(entry.enabled).toBe(false)
  }
  expect(selectAttemptProfile(candidatePool, request).urls).toEqual([])
 })
 it('prioritizes signed directory STUN endpoints ahead of embedded fallbacks', () => {
  const snapshot: NetworkSnapshot = {
   cursor: { generation: 1, serial: 3, digest: 'digest' },
   nodes: [
    { alias: 'cn1', nodeKey: 'key-cn1', relay: 'https://cn1.example', identity: 'https://cn1.example', stun: [new STUNTarget('stun:cn1.example:3478')], roles: ['relay', 'stun'], zone: 'cn', region: 'cn-wuhan', provider: 'aliyun', operator: 'official', capacityMbps: 200, status: 'active' },
    { alias: 'us1', nodeKey: 'key-us1', relay: 'https://us1.example', identity: 'https://us1.example', stun: [new STUNTarget('stun:us1.example:3478')], roles: ['relay', 'stun'], zone: 'global', region: 'us-los-angeles', provider: 'quickpacket', operator: 'official', capacityMbps: 100, status: 'draining' },
    { alias: 'relay-only', nodeKey: 'key-ro', relay: 'https://ro.example', identity: 'https://ro.example', stun: [new STUNTarget('stun:ignored.example:3478')], roles: ['relay'], zone: 'global', region: 'de-frankfurt', provider: 'other', operator: 'official', capacityMbps: 50, status: 'active' },
   ],
   publicSTUN: [
    { target: new STUNTarget(CLOUDFLARE_STUN_SERVER), region: 'global', provider: 'cloudflare', failureDomain: 'directory-cloudflare' },
    { target: new STUNTarget('stun:cn-public.example:3478'), region: 'cn', provider: 'tencent', failureDomain: 'tencent-stun' },
   ],
   notBefore: 0,
   trustedUntil: 1_000_000,
   envelope: '{}',
  }
  const directoryPool = directoryICEEndpointPool(snapshot)
  const byURL = new Map(directoryPool.endpoints.map(endpoint => [endpoint.url, endpoint]))
  expect(byURL.has('stun:us1.example:3478')).toBe(true)
  expect(byURL.has('stun:ignored.example:3478')).toBe(false)
  expect(byURL.get('stun:cn1.example:3478')?.priority).toBe(DIRECTORY_NODE_STUN_PRIORITY)
  expect(byURL.get('stun:us1.example:3478')?.priority).toBe(DIRECTORY_DRAINING_STUN_PRIORITY)
  expect(byURL.get(CLOUDFLARE_STUN_SERVER)).toMatchObject({
   priority: DIRECTORY_PUBLIC_STUN_PRIORITY,
   failureDomain: 'directory-cloudflare',
   region: 'global',
  })
  expect(byURL.get(EXISTING_DEFAULT_STUN_SERVER)?.priority).toBe(FALLBACK_STUN_PRIORITY)
  for (let i = 0; i < 16; i++) {
   const waveRequest: SelectionRequest = { ...request, waveID: `wave-${i}` }
   const primary = selectAttemptProfile(directoryPool, waveRequest)
   expect(new Set(primary.urls)).toEqual(new Set(['stun:cn1.example:3478', 'stun:us1.example:3478']))
   const backup = selectAttemptProfile(directoryPool, {
    ...waveRequest, sequence: waveRequest.sequence + 1,
    usedURLs: primary.urls, usedFailureDomains: primary.failureDomains,
   })
   expect(new Set(backup.urls)).toEqual(new Set(['stun:cn-public.example:3478', CLOUDFLARE_STUN_SERVER]))
  }
  const facts = new ICEFactStore(request.networkGenerationID)
  const primary = selectAttemptProfile(directoryPool, request)
  const backup = selectAttemptProfile(directoryPool, {
   ...request, sequence: request.sequence + 1,
   usedURLs: primary.urls, usedFailureDomains: primary.failureDomains,
  })
  facts.recordProfile(backup, true, request.nowMs)
  expect(selectAttemptProfile(directoryPool, request, facts.snapshot()).urls).toEqual(backup.urls)
 })
 it('ranks active directory STUN ahead of canary, draining, and public tiers', () => {
  const threeNode = directoryICEEndpointPool({
   cursor: { generation: 1, serial: 4, digest: 'digest' },
   nodes: [
    { alias: 'cn1', nodeKey: 'key-cn1', relay: 'https://cn1.example', identity: 'https://cn1.example', stun: [new STUNTarget('stun:cn1.example:3478')], roles: ['relay', 'stun'], zone: 'cn', region: 'cn-wuhan', provider: 'aliyun', operator: 'official', capacityMbps: 200, status: 'active' },
    { alias: 'us1', nodeKey: 'key-us1', relay: 'https://us1.example', identity: 'https://us1.example', stun: [new STUNTarget('stun:us1.example:3478')], roles: ['relay', 'stun'], zone: 'global', region: 'us-los-angeles', provider: 'quickpacket', operator: 'official', capacityMbps: 100, status: 'draining' },
    { alias: 'eu1', nodeKey: 'key-eu1', relay: 'https://eu1.example', identity: 'https://eu1.example', stun: [new STUNTarget('stun:eu1.example:3478')], roles: ['relay', 'stun'], zone: 'global', region: 'eu-frankfurt', provider: 'gtt', operator: 'official', capacityMbps: 300, status: 'active' },
   ],
   publicSTUN: [],
   notBefore: 0,
   trustedUntil: 1_000_000,
   envelope: '{}',
  })
  for (let i = 0; i < 16; i++) {
   const waveRequest: SelectionRequest = { ...request, waveID: `three-${i}` }
   const primary = selectAttemptProfile(threeNode, waveRequest)
   expect(new Set(primary.urls)).toEqual(new Set(['stun:cn1.example:3478', 'stun:eu1.example:3478']))
   const backup = selectAttemptProfile(threeNode, {
    ...waveRequest, sequence: waveRequest.sequence + 1,
    usedURLs: primary.urls, usedFailureDomains: primary.failureDomains,
   })
   expect(backup.urls).toHaveLength(2)
   expect(backup.urls[0]).toBe('stun:us1.example:3478')
  }

  const mixed = directoryICEEndpointPool({
   cursor: { generation: 1, serial: 5, digest: 'digest' },
   nodes: [
    { alias: 'cn1', nodeKey: 'key-cn1', relay: 'https://cn1.example', identity: 'https://cn1.example', stun: [new STUNTarget('stun:cn1.example:3478')], roles: ['relay', 'stun'], zone: 'cn', region: 'cn-wuhan', provider: 'aliyun', operator: 'official', capacityMbps: 200, status: 'active' },
    { alias: 'jp1', nodeKey: 'key-jp1', relay: 'https://jp1.example', identity: 'https://jp1.example', stun: [new STUNTarget('stun:jp1.example:3478')], roles: ['relay', 'stun'], zone: 'global', region: 'jp-tokyo', provider: 'vultr', operator: 'official', capacityMbps: 150, status: 'canary' },
    { alias: 'us1', nodeKey: 'key-us1', relay: 'https://us1.example', identity: 'https://us1.example', stun: [new STUNTarget('stun:us1.example:3478')], roles: ['relay', 'stun'], zone: 'global', region: 'us-los-angeles', provider: 'quickpacket', operator: 'official', capacityMbps: 100, status: 'draining' },
   ],
   publicSTUN: [
    { target: new STUNTarget('stun:cn-public.example:3478'), region: 'cn', provider: 'tencent', failureDomain: 'tencent-stun' },
   ],
   notBefore: 0,
   trustedUntil: 1_000_000,
   envelope: '{}',
  })
  const byURL = new Map(mixed.endpoints.map(endpoint => [endpoint.url, endpoint]))
  expect(byURL.get('stun:cn1.example:3478')?.priority).toBe(DIRECTORY_NODE_STUN_PRIORITY)
  expect(byURL.get('stun:jp1.example:3478')?.priority).toBe(DIRECTORY_CANARY_STUN_PRIORITY)
  expect(byURL.get('stun:us1.example:3478')?.priority).toBe(DIRECTORY_DRAINING_STUN_PRIORITY)
  expect(byURL.get('stun:cn-public.example:3478')?.priority).toBe(DIRECTORY_PUBLIC_STUN_PRIORITY)
  for (let i = 0; i < 16; i++) {
   const waveRequest: SelectionRequest = { ...request, waveID: `mixed-${i}` }
   const primary = selectAttemptProfile(mixed, waveRequest)
   expect(primary.urls).toEqual(['stun:cn1.example:3478', 'stun:jp1.example:3478'])
   const backup = selectAttemptProfile(mixed, {
    ...waveRequest, sequence: waveRequest.sequence + 1,
    usedURLs: primary.urls, usedFailureDomains: primary.failureDomains,
   })
   expect(backup.urls).toEqual(['stun:us1.example:3478', 'stun:cn-public.example:3478'])
  }
 })
 it('keeps reviewed endpoints ahead of lower-trust local endpoints during diversity selection', () => {
  const mixedTrust = new ICEEndpointPool([
   { id: 'rev-a', url: 'stun:rev-a.test:3478', region: 'east', failureDomain: 'dom-a', provider: 'same-provider', family: 'any', trust: 'reviewed', priority: 4, enabled: true },
   { id: 'rev-b', url: 'stun:rev-b.test:3478', region: 'east', failureDomain: 'dom-b', provider: 'same-provider', family: 'any', trust: 'reviewed', priority: 4, enabled: true },
   { id: 'loc-c', url: 'stun:loc-c.test:3478', region: 'west', failureDomain: 'dom-c', provider: 'other-provider', family: 'any', trust: 'local', priority: 4, enabled: true },
  ])
  const selected = selectAttemptProfile(mixedTrust, request)
  expect(new Set(selected.endpointIDs)).toEqual(new Set(['rev-a', 'rev-b']))
 })
 it('keeps one active policy per reachable URL without widening DNS family restrictions', () => {
  const base = pool().endpoints[0]!
  const v4: ICEEndpoint = { ...base, id: 'v4', url: 'stun:HOST.test:03478', family: 'ipv4', priority: 1 }
  const v6: ICEEndpoint = { ...base, id: 'v6', url: 'stun:host.test:3478', family: 'ipv6', priority: 10, trust: 'local' }
  const disabled = { ...base, id: 'disabled', url: v6.url, enabled: false }
  for (const entries of [[disabled, v6, v4], [v4, v6, disabled]]) {
   const directory = new ICEEndpointPool(entries)
   expect(directory.endpoints.map(entry => entry.id)).toEqual(['v4'])
   expect(selectAttemptProfile(directory, request).endpointIDs).toEqual(['v4'])
   expect(selectAttemptProfile(directory, { ...request, ipv6: false }).endpointIDs).toEqual(['v4'])
   expect(selectAttemptProfile(directory, { ...request, ipv4: false }).endpointIDs).toEqual(['v6'])
   expect(selectAttemptProfile(directory, { ...request, ipv4: false, ipv6: false }).urls).toEqual([])
  }
 })
 it('constrains literal IP STUN endpoints to their address family and rejects contradictions', () => {
  const entries: ICEEndpoint[] = [
   { id: 'v4', url: 'stun:192.0.2.1:3478', region: '', failureDomain: 'd4', provider: 'p4', family: 'any', trust: 'local', priority: 1, enabled: true },
   { id: 'v6', url: 'stun:[2001:db8::1]:3478', region: '', failureDomain: 'd6', provider: 'p6', family: 'any', trust: 'local', priority: 1, enabled: true },
   { id: 'mapped', url: 'stun:[::ffff:198.51.100.1]:3478', region: '', failureDomain: 'dm', provider: 'pm', family: 'any', trust: 'local', priority: 0, enabled: true },
  ]
  const literalPool = new ICEEndpointPool(entries)
  expect(entries[0]!.family).toBe('any')
  expect(entries[1]!.family).toBe('any')
  expect(entries[2]!.family).toBe('any')
  expect(literalPool.endpoints.map(endpoint => [endpoint.id, endpoint.url, endpoint.family])).toEqual([
   ['v4', 'stun:192.0.2.1:3478', 'ipv4'],
   ['v6', 'stun:[2001:db8::1]:3478', 'ipv6'],
   ['mapped', 'stun:198.51.100.1:3478', 'ipv4'],
  ])
  expect(selectAttemptProfile(literalPool, { ...request, ipv4: true, ipv6: false }).endpointIDs).toEqual(['v4', 'mapped'])
  expect(selectAttemptProfile(literalPool, { ...request, ipv4: false, ipv6: true }).endpointIDs).toEqual(['v6'])
  expect(() => new ICEEndpointPool([{ ...entries[0]!, family: 'ipv6' }])).toThrow()
  expect(() => new ICEEndpointPool([{ ...entries[1]!, family: 'ipv4' }])).toThrow()
  expect(() => new ICEEndpointPool([{ ...entries[2]!, family: 'ipv6' }])).toThrow()
 })
 it('canonicalizes STUN URLs and rejects malformed STUN hosts in ICEEndpointPool', () => {
  const base = pool().endpoints[0]!
  for (const url of [
   'stun:[not-an-ip]:3478',
   'stun:[192.0.2.1]:3478',
   'stun:host_name:3478',
   'stun:%68ost:3478',
   'stun:host\\other:3478',
   'stun:0177.0.0.1:3478',
  ]) {
   expect(() => new ICEEndpointPool([{ ...base, url }])).toThrow()
  }
  const canonicalPool = new ICEEndpointPool([
   { ...base, id: 'upper', url: 'stun:STUN.Example:03478' },
   { ...base, id: 'v6', url: 'stun:[2001:db8:0:0::1]:3478' },
   { ...base, id: 'mapped', url: 'stun:[::ffff:192.0.2.1]:3478' },
  ])
  expect(canonicalPool.endpoints.map(endpoint => endpoint.url)).toEqual([
   'stun:stun.example:3478',
   'stun:[2001:db8::1]:3478',
   'stun:192.0.2.1:3478',
  ])
 })
 it('deduplicates directory STUN endpoints canonically and preserves highest-priority metadata', () => {
  const active = {
   alias: 'active', nodeKey: 'key-a', relay: 'https://active.example', identity: 'https://active.example',
   stun: [new STUNTarget('stun:TEST.EXAMPLE:03478'), new STUNTarget('stun:STUN.CLOUDFLARE.COM:03478')],
   roles: ['relay', 'stun'], zone: 'global' as const, region: 'east', provider: 'primary', operator: 'current',
   capacityMbps: 200, status: 'active' as const,
  }
  const draining = {
   alias: 'draining', nodeKey: 'key-d', relay: 'https://draining.example', identity: 'https://draining.example',
   stun: [new STUNTarget('stun:test.example:3478')],
   roles: ['relay', 'stun'], zone: 'global' as const, region: 'west', provider: 'retired', operator: 'old',
   capacityMbps: 100, status: 'draining' as const,
  }
  const tied = { ...active, alias: 'tied', region: 'south' }
  const expected = {
   id: 'directory:stun:test.example:3478',
   url: 'stun:test.example:3478',
   region: 'east',
   provider: 'primary',
   failureDomain: 'current:primary:east',
   family: 'any',
   trust: 'reviewed',
   priority: DIRECTORY_NODE_STUN_PRIORITY,
   enabled: true,
  }
  for (const nodes of [[draining, active, tied], [active, tied, draining]]) {
   const directoryPool = directoryICEEndpointPool({
    cursor: { generation: 1, serial: 6, digest: 'digest' },
    nodes,
    publicSTUN: [{ target: new STUNTarget('stun:stun.cloudflare.com:3478'), region: 'global', provider: 'cf-public', failureDomain: 'cf-public' }],
    notBefore: 0,
    trustedUntil: 1_000_000,
    envelope: '{}',
   })
   const matches = directoryPool.endpoints.filter(endpoint => endpoint.url === 'stun:test.example:3478')
   expect(matches).toEqual([expected])
   const cfMatches = directoryPool.endpoints.filter(endpoint => endpoint.url === CLOUDFLARE_STUN_SERVER)
   expect(cfMatches).toHaveLength(1)
   expect(cfMatches[0]!.priority).toBe(DIRECTORY_NODE_STUN_PRIORITY)
  }

  const targetsPerNode = 4
  const fullDraining = Array.from({ length: MAXIMUM_CATALOG_ENDPOINTS / targetsPerNode }, (_, node) => ({
   ...draining,
   alias: `old${node}`,
   stun: Array.from({ length: targetsPerNode }, (_, index) => new STUNTarget(`stun:node${node * targetsPerNode + index}.example:3478`)),
  }))
  const fullPool = directoryICEEndpointPool({
   cursor: { generation: 1, serial: 7, digest: 'digest' },
   nodes: [
    ...fullDraining,
    { ...active, stun: [new STUNTarget('stun:overflow.example:3478'), new STUNTarget('stun:NODE0.EXAMPLE:03478')] },
   ],
   publicSTUN: [],
   notBefore: 0,
   trustedUntil: 1_000_000,
   envelope: '{}',
  })
  expect(fullPool.endpoints).toHaveLength(MAXIMUM_CATALOG_ENDPOINTS)
  expect(fullPool.endpoints[0]).toMatchObject({
   id: 'directory:stun:node0.example:3478',
   url: 'stun:node0.example:3478',
   priority: DIRECTORY_NODE_STUN_PRIORITY,
   provider: 'primary',
   region: 'east',
  })

  expect(fullPool.endpoints.some(endpoint => endpoint.url === 'stun:overflow.example:3478')).toBe(false)
 })
 it('reuses a verified pool only while the source snapshot is trusted', async () => {
  const seed = await verifyDirectory(JSON.stringify(release.snapshot), release.network, release.roots)
  let now = seed.trustedUntil - 1
  const network = new BuiltinNetwork(undefined, {
   release: { ...release, mirrors: [] },
   directory: { cache: new MemoryDirectoryCache(), now: () => now },
  })
  try {
   const source = network.iceEndpoints()
   if (!('current' in source)) throw new Error('Missing directory endpoint source')
   await source.localVerification
   const fresh = source.current()
   expect(fresh.endpoints.some(endpoint => endpoint.priority > FALLBACK_STUN_PRIORITY)).toBe(true)
   expect(source.current()).toBe(fresh)
   now = seed.trustedUntil
   expect(source.current().endpoints).toEqual(defaultICEEndpointPool().endpoints)
  } finally {
   network.close()
  }
 })
})
