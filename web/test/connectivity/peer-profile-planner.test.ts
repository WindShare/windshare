import { expect, it } from 'vitest'
import { PeerProfilePlanner } from '../../src/connectivity/peer-set/profile-planner'
import { ENDPOINT_FAILURE_COOLDOWN_MS, ICEEndpointPool, type ICEEndpoint } from '../../src/connectivity/ice-policy/endpoints'
import { candidateFact } from '../../src/connectivity/peer-set/provider-facts'
import { PeerNetworkGeneration } from '../../src/connectivity/peer-set/network-generation'
import { defaultICEEndpointPool } from '../../src/connectivity/ice-policy/defaults'

function singletonPlanner(): PeerProfilePlanner {
  return new PeerProfilePlanner(new ICEEndpointPool(defaultICEEndpointPool().endpoints.slice(0, 1)))
}

const reviewed: ICEEndpoint = {
  id: 'a', url: 'stun:a.test:3478', region: 'east', failureDomain: 'a', provider: 'same',
  family: 'any', trust: 'reviewed', enabled: true, priority: 2,
}
const second = { ...reviewed, id: 'b', url: 'stun:b.test:3478', failureDomain: 'b', priority: 1 }
const local: ICEEndpoint = {
  ...reviewed, id: 'local', url: 'stun:local.test:3478', provider: 'other', failureDomain: 'local', trust: 'local',
}

it('restores reviewed targets after cooldown even if a mixed profile produced a reflexive candidate', () => {
  const planner = new PeerProfilePlanner(new ICEEndpointPool([reviewed, second, local]))
  const initial = planner.select(1, 1, 0)
  planner.observe(initial, { kind: 'ice-error', code: 701, endpoint: second.url }, 0)
  const mixed = planner.select(2, 2, 1000)
  expect(mixed.endpointIDs).toEqual(['a', 'local'])
  planner.observe(mixed, candidateFact('candidate:1 1 udp 1 192.0.2.1 5000 typ srflx', 'accepted'), 1001)
  expect(planner.select(3, 3, ENDPOINT_FAILURE_COOLDOWN_MS).endpointIDs).toEqual(['a', 'b'])
})

it('keeps a successful local backup below both eligible reviewed targets in the next wave', () => {
  const planner = new PeerProfilePlanner(new ICEEndpointPool([reviewed, second, local]))
  planner.select(1, 1, 0)
  const backup = planner.select(1, 2, 1000)
  expect(backup.endpointIDs).toEqual(['local'])
  planner.observe(backup, candidateFact('candidate:1 1 udp 1 192.0.2.1 5000 typ srflx', 'accepted'), 1001)
  expect(planner.select(2, 3, 2000).endpointIDs).toEqual(['a', 'b'])
})

it('spends one slot per STUN target and keeps its cooldown across configuration ID changes', () => {
  const alias = { ...second, url: 'stun:A.TEST:03478' }
  let pool = new ICEEndpointPool([alias, reviewed, local])
  const planner = new PeerProfilePlanner({ localVerification: Promise.resolve(), current: () => pool })
  const first = planner.select(1, 1, 0)
  expect(first.urls).toEqual([reviewed.url, local.url])
  expect(first.endpointIDs).toEqual(['a', 'local'])
  planner.observe(first, { kind: 'ice-error', code: 701, endpoint: reviewed.url }, 0)
  pool = new ICEEndpointPool([alias, local])
  expect(planner.select(2, 2, 1000).urls).toEqual([local.url])
  expect(planner.select(3, 3, ENDPOINT_FAILURE_COOLDOWN_MS).endpointIDs).toEqual(['b', 'local'])
})

it('cannot rediscover the same target as a backup or expand a settled wave by reassigning an ID', () => {
  let pool = new ICEEndpointPool([reviewed])
  const planner = new PeerProfilePlanner({ localVerification: Promise.resolve(), current: () => pool })
  planner.select(1, 1, 0)
  pool = new ICEEndpointPool([{ ...second, url: reviewed.url }, local])
  expect(planner.select(1, 2, 1000).urls).toEqual([local.url])
  pool = new ICEEndpointPool([{ ...local, url: second.url }])
  expect(planner.select(1, 3, 2000).urls).toEqual([])
  expect(planner.select(2, 4, 3000).urls).toEqual([second.url])
})

it('reuses only eligible primaries while all backup targets are cooling down', () => {
  const planner = new PeerProfilePlanner(new ICEEndpointPool([reviewed, second, local]))
  const primary = planner.select(1, 1, 0)
  planner.observe(primary, { kind: 'ice-error', endpoint: second.url, code: 701 }, 1)
  const backup = planner.select(1, 2, 1000)
  expect(backup.urls).toEqual([local.url])
  planner.observe(backup, { kind: 'ice-error', endpoint: local.url, code: 701 }, 1001)
  expect(planner.select(1, 3, 2000).urls).toEqual([reviewed.url])
  expect(planner.select(1, 4, 1001 + ENDPOINT_FAILURE_COOLDOWN_MS).urls).toEqual([local.url])
})

it('prefers surviving backups and rechecks primary URLs against the current directory', () => {
  const other = { ...local, id: 'other', url: 'stun:other.test:3478', failureDomain: 'other' }
  let pool = new ICEEndpointPool([reviewed, second, local, other])
  const planner = new PeerProfilePlanner({ localVerification: Promise.resolve(), current: () => pool })
  planner.select(1, 1, 0)
  expect(new Set(planner.select(1, 2, 1000).urls)).toEqual(new Set([local.url, other.url]))
  pool = new ICEEndpointPool([reviewed, second, other])
  expect(planner.select(1, 3, 2000).urls).toEqual([other.url])
  pool = new ICEEndpointPool([{ ...reviewed, id: 'renamed' }, { ...second, url: 'stun:new.test:3478' }])
  const retry = planner.select(1, 4, 3000)
  expect(retry.urls).toEqual([reviewed.url])
  expect(retry.endpointIDs).toEqual(['renamed'])
})

it('retains singleton primary STUN across every later fresh attempt', () => {
  const planner = singletonPlanner()
  const primary = planner.select(1, 1, 0)
  expect(primary.urls).toHaveLength(1)
  for (let attempt = 2; attempt <= 6; attempt++) {
    expect(planner.select(1, attempt, attempt * 1000).urls).toEqual(primary.urls)
  }
})

it('rotates once into unused domains and reuses backup across network notices without expanding the footprint', () => {
  const pool = new ICEEndpointPool(Array.from({ length: 8 }, (_, index) => ({
    id: String(index), url: `stun:stun${index}.example:3478`, failureDomain: String(index),
    region: '', provider: '', family: 'any', trust: 'local', enabled: true, priority: 1,
  })))
  const planner = new PeerProfilePlanner(pool, new PeerNetworkGeneration())
  const first = planner.select(1, 1, 0)
  const backup = planner.select(1, 2, 1000)
  expect(new Set([...first.endpointIDs, ...backup.endpointIDs]).size).toBe(4)
  planner.networkChanged(2000)
  const third = planner.select(1, 3, 2000)
  expect(new Set(third.endpointIDs)).toEqual(new Set(backup.endpointIDs))
  expect(third.networkGenerationID).not.toBe(backup.networkGenerationID)
  expect(new Set(planner.select(1, 4, 3000).endpointIDs)).toEqual(new Set(backup.endpointIDs))
})

it('cools attributable failures without converting profile exhaustion into permanent host-only recovery', () => {
  const planner = singletonPlanner()
  const first = planner.select(1, 1, 0)
  planner.observe(first, { kind: 'ice-error', endpoint: first.urls[0]!, code: 701 }, 1)
  expect(planner.select(1, 2, 1000).urls).toEqual([])
  expect(planner.select(1, 3, 31_000).urls).toEqual(first.urls)
  expect(new PeerProfilePlanner(new ICEEndpointPool()).select(1, 1, 0).urls).toEqual([])
})

it('resyncs ICEFactStore when the shared PeerNetworkGeneration rotates externally', () => {
  const pool = new ICEEndpointPool(defaultICEEndpointPool().endpoints.slice(0, 1))
  const network = new PeerNetworkGeneration()
  const planner = new PeerProfilePlanner(pool, network)
  const first = planner.select(1, 1, 0)
  planner.observe(first, { kind: 'ice-error', endpoint: first.urls[0]!, code: 701 }, 1)
  expect(planner.select(1, 2, 500).urls).toEqual([])

  // External generation rotation must clear old-generation cooldowns and keep recording new-generation failures.
  network.changed(1_000)
  const second = planner.select(2, 3, 1_000)
  expect(second.networkGenerationID).toBe(network.id)
  expect(second.urls).toEqual(first.urls)

  planner.observe(second, { kind: 'ice-error', endpoint: second.urls[0]!, code: 701 }, 1_001)
  expect(planner.select(2, 4, 2_000).urls).toEqual([])

  // Stale failures from an older generation must not cool down the active generation.
  network.changed(3_000)
  planner.observe(first, { kind: 'ice-error', endpoint: first.urls[0]!, code: 701 }, 3_001)
  expect(planner.select(3, 5, 3_002).urls).toEqual(first.urls)
})
