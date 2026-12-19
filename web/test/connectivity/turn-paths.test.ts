import { expect, it } from 'vitest'
import { TURNPaths } from '../../src/connectivity/turn-paths'
import { TURNDeliveryPressure } from '../../src/connectivity/turn-demand'
import type { TURNTraceStage } from '../../src/connectivity/diagnostics'
import type { PeerAdmittedLane, PeerAttemptResult } from '../../src/connectivity/peer-failure'
import { createPeerAttemptIdentity, type PeerPathIdentity } from '../../src/session/identities'
import { PeerSlotPool, type PeerAttemptOrdinal } from '../../src/session/peer-slots/slots'
import { decodeTURNDemand, encodeTURNGrants, type TURNDemand, type TURNGrant, type TURNStatus } from '../../src/protocol/turn-control'

const network = {
  queuedBytes: 1, queuedBlocks: 1, networkWaitingBytes: 1, capacityWaitingBytes: 0, unfinishedBytes: 0,
  inFlightBytes: 0, remainingBytes: 8 * 1024 * 1024, remainingKnown: true, usefulBytes: 0, outputBytes: 0,
}
const settle = () => new Promise<void>((resolve) => queueMicrotask(() => queueMicrotask(() => queueMicrotask(resolve))))
const MiB = 1024 * 1024

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(done => { resolve = done })
  return { promise, resolve }
}

function fixture(
  release?: (lane: PeerAdmittedLane) => Promise<void>,
  onTrace?: (stage: TURNTraceStage, lane?: PeerAdmittedLane) => void,
) {
  let now = 1000, value = 0
  let current = network
  let activeLanes = new Set([1])
  const epochs = new Map([[1, 0]])
  let listener: ((body: Uint8Array<ArrayBuffer>) => void) | undefined
  const usable = (lane: PeerAdmittedLane) => activeLanes.has(lane.laneId) && epochs.get(lane.laneId) === lane.laneEpoch
  const retireLaneIfCovered = (old: PeerAdmittedLane, successor?: PeerAdmittedLane) => {
    if (successor) {
      if (!usable(successor) || (successor.laneId === old.laneId && successor.laneEpoch === old.laneEpoch)) return
    } else if (usable(old) && activeLanes.size < 2) return
    if (usable(old)) activeLanes.delete(old.laneId)
    return Promise.resolve()
  }
  const slots = new PeerSlotPool()
  const delivered = new Set<string>()
  const laneKey = (lane: PeerAdmittedLane) => `${lane.laneId}:${lane.laneEpoch}`
  const requests: TURNDemand[] = []
  const attempts: Array<{ grant: TURNGrant; ordinal: PeerAttemptOrdinal; path: PeerPathIdentity; finish: (result: PeerAttemptResult) => void }> = []
  const released: number[] = []
  const traces: Array<{ stage: TURNTraceStage; grantId?: string; reason?: string; path?: PeerPathIdentity; lane?: PeerAdmittedLane }> = []
  const manager = new TURNPaths({
    demand: () => current, now: () => now, slots, identity: () => new Uint8Array(16).fill(++value),
    hasDelivered: (lane) => delivered.has(laneKey(lane)),
    session: {
      subscribeTURNControls: (cb) => { listener = cb; return () => { listener = undefined } },
      sendTURNControl: async (b) => { requests.push(decodeTURNDemand(b)) },
      availableLaneIds: () => [...activeLanes],
      laneEpoch: (id) => epochs.get(id),
      retireLaneIfCovered,
    },
    start: (grant, path, ordinal) => {
      const { promise, resolve } = deferred<PeerAttemptResult>()
      attempts.push({ grant, ordinal, path, finish: (result) => {
        if (result.type === 'admitted') {
          epochs.set(result.lane.laneId, result.lane.laneEpoch)
          activeLanes.add(result.lane.laneId)
        }
        resolve(result)
      } })
      return {
        attemptId: createPeerAttemptIdentity(new Uint8Array(16).fill(3)),
        result: promise, cancel: (owner) => resolve({ type: 'lifecycle-cancelled', owner }),
      }
    },
    release: async (lane) => {
      released.push(lane.laneId)
      if (epochs.get(lane.laneId) === lane.laneEpoch) activeLanes.delete(lane.laneId)
      await release?.(lane)
    },
    trace: (stage, detail, path, lane) => {
      traces.push({ stage, ...(detail.grantId && { grantId: detail.grantId }), ...(detail.reason && { reason: detail.reason }),
        ...(path && { path }), ...(lane && { lane }) })
      onTrace?.(stage, lane)
    },
  })
  return {
    manager, slots, attempts, requests, released, traces, epochs, retireLaneIfCovered,
    step: (elapsed: number, d = network) => { now += elapsed; current = d; manager.step(d) },
    advance: (elapsed: number, d = network) => { now += elapsed; current = d },
    available: (...ids: number[]) => { activeLanes = new Set(ids) },
    deliver: (lane: PeerAdmittedLane) => { delivered.add(laneKey(lane)) },
    reply: (status: TURNStatus = 'ok', services = status === 'ok' ? ['home'] : [], ttl = 60_000n,
      request = requests.at(-1)!, recheck = { parallelMs: 0n, fallbackMs: 0n }, renewAfterMs = ttl - ttl / 4n,
      fallback: readonly string[] = []) =>
      listener!(encodeTURNGrants({ requestId: request.requestId, status, hasFallback: true, recheck,
        grants: services.map(serviceId => ({
          serviceId, role: fallback.includes(serviceId) ? 'fallback' : 'parallel', grantId: new Uint8Array(16).fill(++value), urls: ['turn:localhost'],
          username: 'u', password: 'p', validForMs: ttl, renewAfterMs,
        })),
      })),
  }
}

const tail = { ...network, queuedBytes: 0, queuedBlocks: 0, inFlightBytes: 4096, remainingBytes: 4096,
  unfinishedBytes: 4096, networkWaitingBytes: 0 }
const blocked = { ...network, networkWaitingBytes: 0, remainingBytes: 1 }
const cooldown = { parallelMs: 0n, fallbackMs: 6000n }

function deferredInitialFallback() {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  f.step(3000)
  f.reply('ok', [], 0n, undefined, cooldown)
  return f
}

it('rechecks initial fallback quota only after tail fragments stop advancing', async () => {
  const f = deferredInitialFallback()
  let unfinishedBytes = tail.unfinishedBytes
  for (let i = 0; i < 7; i++) {
    unfinishedBytes -= 128
    f.step(1000, { ...tail, unfinishedBytes })
  }
  f.step(2999, { ...tail, unfinishedBytes })
  expect(f.requests).toHaveLength(2)
  f.step(1, { ...tail, unfinishedBytes })
  expect(f.requests).toHaveLength(3)
  expect(f.requests.at(-1)).toMatchObject({ mode: 'all', serviceIds: [] })
  f.reply('ok', ['backup'], 0n, undefined, undefined, 0n, ['backup'])
  f.step(1000, { ...tail, unfinishedBytes })
  expect(f.attempts).toHaveLength(1)
  expect(f.requests).toHaveLength(3)
  await f.manager.reset()
})

it('retries a lost fallback recheck only once the tail stalls again', async () => {
  const f = deferredInitialFallback()
  f.step(3000, tail)
  f.step(3000, tail)
  const lost = f.requests.at(-1)!
  f.step(8000, tail)
  f.step(1999, tail)
  const progress = { ...tail, unfinishedBytes: tail.unfinishedBytes - 128 }
  f.step(1, progress)
  f.reply('ok', [], 0n, lost)
  f.step(2999, progress)
  expect(f.requests).toHaveLength(3)
  f.step(1, progress)
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'all', 'all'])
  f.reply('ok', [])
  f.step(60_000, progress)
  expect(f.requests).toHaveLength(4)
  await f.manager.reset()
})

it('bounds retries of a lost parallel recheck while waiting for a route', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 6000n, fallbackMs: 0n })
  f.step(6000, blocked)
  expect(f.requests).toHaveLength(2)
  for (const delay of [2000, 10_000, 30_000]) {
    const count = f.requests.length
    f.step(8000, blocked)
    f.step(delay - 1, blocked)
    expect(f.requests).toHaveLength(count)
    f.step(1, blocked)
    expect(f.requests).toHaveLength(count + 1)
    expect(f.requests.at(-1)).toMatchObject({ mode: 'parallel', serviceIds: [] })
  }
  f.step(8000, blocked)
  f.step(3_600_000, blocked)
  expect(f.requests).toHaveLength(5)
  await f.manager.reset()
})

it.each([[6000n, 2000], [7000n, 0]] as const)(
  'charges a lost joint request only for deadlines due at send (parallel %i ms)', async (parallelMs, wait) => {
    const f = fixture()
    f.step(0)
    f.reply('ok', [])
    f.step(3000)
    f.reply('ok', [], 0n, undefined, { parallelMs, fallbackMs: 6000n })
    f.step(6000, blocked)
    const parallelOnly = { ...network, remainingBytes: 1 }
    f.step(8000, parallelOnly)
    if (wait) expect(f.requests).toHaveLength(3)
    f.step(wait, parallelOnly)
    expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'all', 'parallel'])
    await f.manager.reset()
  },
)

it('keeps the recheck claimed while a reply observer samples demand', async () => {
  const f = fixture(undefined, stage => {
    if (stage === 'turn_grants_received' && f.requests.length === 2) f.step(0, blocked)
  })
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 6000n, fallbackMs: 0n })
  f.step(6000, blocked)
  f.reply('ok', [])
  f.step(60_000, blocked)
  expect(f.requests).toHaveLength(2)
  await f.manager.reset()
})

it('stops sampling when a timeout observer ends the download', async () => {
  const f = fixture(undefined, stage => {
    if (stage === 'turn_request_missed') void f.manager.reset()
  })
  f.step(0)
  f.step(8000)
  expect(f.requests).toHaveLength(1)
  await f.manager.reset()
})

it('holds the initial fallback recheck until an eligible read needs a route', async () => {
  const f = deferredInitialFallback()
  f.step(5999, blocked)
  f.step(1, { ...blocked, capacityWaitingBytes: 1 })
  f.step(1000, { ...network, remainingBytes: 1 })
  f.available()
  f.step(1000, blocked)
  f.available(1)
  expect(f.requests).toHaveLength(2)
  f.step(1000, blocked)
  expect(f.requests).toHaveLength(3)
  expect(f.requests.at(-1)).toMatchObject({ mode: 'all', serviceIds: [] })
  f.reply('ok', [], 0n, undefined, cooldown)
  await f.manager.reset()
  f.step(6000, blocked)
  expect(f.requests).toHaveLength(3)
})

it('rechecks initial parallel quota without discovering fallback services on route loss', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 6000n, fallbackMs: 0n })
  f.step(5999, blocked)
  expect(f.requests).toHaveLength(1)
  f.step(1, blocked)
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'parallel'])
  f.reply('ok', [])
  f.step(1000, blocked)
  expect(f.requests).toHaveLength(2)
  await f.manager.reset()
})

it('keeps short transfers out of discovery without a prior recheck', () => {
  const f = fixture()
  f.step(0, { ...network, remainingBytes: MiB })
  f.step(1000, blocked)
  f.step(1000, tail)
  f.step(3000, tail)
  expect(f.requests).toHaveLength(0)
})

async function activeFallback() {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  f.step(3000)
  f.reply('ok', ['backup'], 31_000n, undefined, undefined, 1000n, ['backup'])
  const lane = { laneId: 2, laneEpoch: 1 }
  f.attempts[0]!.finish({ type: 'admitted', lane })
  await settle()
  const lose = () => {
    f.available(1)
    f.manager.detached(f.attempts[0]!.path, lane)
  }
  return { f, lose }
}

it.each(['quota-first', 'loss-first'])('recovers a detached service on a stalled tail only (%s)', async order => {
  const { f, lose } = await activeFallback()
  f.step(0, tail)
  if (order === 'loss-first') lose()
  f.step(3000, tail)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  f.reply('ok', [], 0n, undefined, cooldown)
  if (order === 'quota-first') lose()
  expect(f.slots.available).toBe(8)
  const start = f.requests.length
  let unfinishedBytes = tail.unfinishedBytes
  for (let i = 0; i < 7; i++) {
    unfinishedBytes -= 128
    f.step(1000, { ...tail, unfinishedBytes })
  }
  f.step(2999, { ...tail, unfinishedBytes })
  expect(f.requests).toHaveLength(start)
  f.step(1, { ...tail, unfinishedBytes })
  expect(f.requests).toHaveLength(start + 1)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  f.reply('ok', ['backup'], 0n, undefined, undefined, 0n, ['backup'])
  expect(f.attempts).toHaveLength(2)
  await f.manager.reset()
})

it('recovers a route-blocked read after cooling, without polling during a sink wait or a control outage', async () => {
  const { f, lose } = await activeFallback()
  f.step(1000, blocked)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  f.reply('ok', [], 0n, undefined, cooldown)
  lose()
  const start = f.requests.length
  f.step(5999, blocked)
  f.step(1, { ...blocked, capacityWaitingBytes: 1 })
  f.available()
  f.step(5000, blocked)
  f.available(1)
  const leases = Array.from({ length: 8 }, () => f.slots.acquire())
  f.step(5000, blocked)
  expect(f.requests).toHaveLength(start)
  leases.forEach(lease => lease.close())
  f.step(1000, blocked)
  expect(f.requests).toHaveLength(start + 1)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  await f.manager.reset()
  f.step(10_000, blocked)
  expect(f.requests).toHaveLength(start + 1)
})

it('keeps parallel recovery independent from idle fallback after mixed admission', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  f.step(3000)
  f.reply('ok', ['backup', 'fast'], 0n, undefined, undefined, 0n, ['backup'])
  for (const [index, attempt] of f.attempts.entries()) {
    const lane = { laneId: index + 2, laneEpoch: 1 }
    attempt.finish({ type: 'admitted', lane })
    await settle()
    f.manager.detached(attempt.path, lane)
  }
  f.available(1)
  const fast = { ...network, usefulBytes: 20 * MiB }
  f.step(2000, fast)
  expect(f.requests.slice(2).map(r => r.serviceIds)).toEqual([['fast']])
  f.reply('ok', ['fast'], 0n)
  f.step(3000, fast)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  f.reply('ok', [], 0n, undefined, cooldown)
  f.step(1000, fast)
  expect(f.requests.at(-1)).toMatchObject({ mode: 'all', serviceIds: [] })
  f.reply('ok', ['extra'], 0n)
  expect(f.attempts).toHaveLength(4)
  await f.manager.reset()
})

it('keeps all four healthy replacements when a detached service becomes eligible again', async () => {
  const { f, lose } = await activeFallback()
  f.step(1000, blocked)
  f.reply('ok', [], 0n, undefined, cooldown)
  lose()
  f.step(1)
  expect(f.requests.at(-1)?.serviceIds).toEqual([])
  f.reply('ok', ['a', 'b', 'c', 'd'], 0n)
  for (const [index, attempt] of f.attempts.slice(1).entries()) {
    attempt.finish({ type: 'admitted', lane: { laneId: index + 3, laneEpoch: 1 } })
  }
  await settle()
  const start = f.requests.length
  f.step(8000, blocked)
  expect(f.requests).toHaveLength(start)
  expect(f.released).toEqual([])
  expect(f.slots.available).toBe(4)
  await f.manager.reset()
})

it('rechecks deferred capacity only when the quota window reopens and delivery still needs it', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  f.step(3000)
  expect(f.requests.at(-1)?.mode).toBe('all')
  f.reply('ok', [], 0n, undefined, { parallelMs: 0n, fallbackMs: 120_000n })
  f.step(119_999)
  expect(f.requests).toHaveLength(2)
  f.step(1)
  expect(f.requests).toHaveLength(3)
  f.reply('ok', ['home'])
  expect(f.attempts).toHaveLength(1)
  await f.manager.reset()
})

it('does not restart transient retries every time a sibling reaches its recheck deadline', () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  let elapsed = 0
  for (const delay of [3000, 2000, 10_000, 30_000]) {
    elapsed += delay
    f.step(delay)
    f.reply('retry_later', [], 0n, undefined, { parallelMs: 0n, fallbackMs: BigInt(60_000 - elapsed) })
  }
  f.step(60_000 - elapsed)
  expect(f.requests).toHaveLength(6)
  f.reply('retry_later', [], 0n, undefined, { parallelMs: 0n, fallbackMs: 60_000n })
  f.step(59_999)
  expect(f.requests).toHaveLength(6)
  f.step(1)
  expect(f.requests).toHaveLength(7)
})

it.each([0n, 600_000n])('reserves a delayed issuer probe for renewed pressure (prior deadline %s)', (prior) => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 5000n, fallbackMs: 0n })
  f.step(3000)
  f.reply('ok', [], 0n, undefined, { parallelMs: 2000n, fallbackMs: prior })
  f.step(2000, { ...network, usefulBytes: 10 * MiB })
  f.reply('ok', [], 0n, undefined, { parallelMs: 0n, fallbackMs: 300_000n })
  f.step(300_000, { ...network, usefulBytes: 610 * MiB })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'parallel'])
  f.step(3000, { ...network, usefulBytes: 610 * MiB })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'parallel', 'all'])
})

it('rechecks parallel quota after escalation without spending a quiet fallback budget', () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 60_000n, fallbackMs: 0n })
  f.step(3000)
  f.reply('ok', [], 0n, undefined, { parallelMs: 57_000n, fallbackMs: 90_000n })
  for (let second = 4; second < 60; second++) f.step(1000, { ...network, usefulBytes: (second - 3) * 2 * MiB })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all'])
  f.step(1000, { ...network, usefulBytes: 114 * MiB })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'parallel'])
  f.reply('ok', [])
  f.step(33_000, { ...network, usefulBytes: 180 * MiB })
  expect(f.requests).toHaveLength(3)
  f.step(3000, { ...network, usefulBytes: 180 * MiB })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'parallel', 'all'])
})

it('renews a rebound credential on its original schedule and waits out a targeted quota', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', ['home'], 31_000n, undefined, undefined, 1000n)
  f.attempts[0]!.finish({ type: 'admitted', lane: { laneId: 2, laneEpoch: 1 } })
  await settle()
  const tail = { ...network, unfinishedBytes: 1, networkWaitingBytes: 0 }
  f.step(999, tail)
  expect(f.requests).toHaveLength(1)
  f.step(1, tail)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
  f.reply('ok', [], 0n, undefined, { parallelMs: 0n, fallbackMs: 120_000n })
  f.step(119_999, tail)
  expect(f.requests).toHaveLength(2)
  expect(f.released).toEqual([])
  f.step(1, tail)
  expect(f.requests).toHaveLength(3)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
  await f.manager.reset()
})

it('releases a detached cooling service for backfill without restarting a healthy sibling', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', ['limited', 'healthy'], 0n)
  const lost = { laneId: 2, laneEpoch: 1 }
  f.attempts[0]!.finish({ type: 'admitted', lane: lost })
  f.attempts[1]!.finish({ type: 'admitted', lane: { laneId: 3, laneEpoch: 1 } })
  await settle()
  f.manager.detached(f.attempts[0]!.path, lost)
  f.step(2000)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['limited'])
  f.reply('ok', [], 0n, undefined, { parallelMs: 120_000n, fallbackMs: 0n })
  f.step(1)
  expect(f.requests.at(-1)?.serviceIds).toEqual([])
  f.reply('ok', ['healthy', 'new'], 0n, undefined, { parallelMs: 119_999n, fallbackMs: 0n })
  expect(f.attempts).toHaveLength(3)
  expect(f.attempts[2]!.ordinal.peerSlot).toBe(f.attempts[0]!.ordinal.peerSlot)
  await f.manager.reset()
})

it('reuses a slot for ordinary renewal and authenticates a spare before retiring the last lane', async () => {
  const f = fixture()
  f.step(0)
  f.reply()
  const first = f.attempts[0]!
  first.finish({ type: 'admitted', lane: { laneId: 2, laneEpoch: 1 } })
  await settle()
  f.available(1, 2)
  f.step(46_000)
  expect(f.requests.at(-1)!.serviceIds).toEqual(['home'])
  f.reply()
  await settle()
  const second = f.attempts[1]!
  expect(second.path).toBe(first.path)
  expect(second.ordinal).toEqual({ peerSlot: first.ordinal.peerSlot, attemptSequence: 2n })
  expect(f.released).toEqual([2])
  second.finish({ type: 'admitted', lane: { laneId: 3, laneEpoch: 1 } })
  await settle()
  f.available(3)
  f.step(46_000)
  f.reply()
  await settle()
  const spare = f.attempts[2]!
  expect(spare.ordinal.peerSlot).not.toBe(second.ordinal.peerSlot)
  expect(spare.path).not.toBe(second.path)
  expect(f.released).toEqual([2])
  spare.finish({ type: 'lifecycle-cancelled', owner: 'last-activation' })
  await settle()
  expect(f.released).toEqual([2])
  f.step(2000)
  f.reply()
  await settle()
  const successor = f.attempts[3]!
  expect(successor.path).toBe(spare.path)
  expect(successor.ordinal.attemptSequence).toBe(2n)
  successor.finish({ type: 'admitted', lane: { laneId: 4, laneEpoch: 1 } })
  await settle()
  expect(f.released).toEqual([2, 3])
  await f.manager.reset()
  expect(f.released).toEqual([2, 3, 4])
  const closed = f.traces.filter(t => t.stage === 'turn_path_closed')
  expect(closed.map(t => t.grantId)).toEqual(f.traces.filter(t => t.stage === 'turn_path_admitted').map(t => t.grantId))
  expect(closed.map(t => ({ stage: t.stage, path: t.path, reason: t.reason, lane: t.lane }))).toEqual([
    { stage: 'turn_path_closed', reason: 'owner_closed', path: first.path, lane: { laneId: 2, laneEpoch: 1 } },
    { stage: 'turn_path_closed', reason: 'owner_closed', path: second.path, lane: { laneId: 3, laneEpoch: 1 } },
    { stage: 'turn_path_closed', reason: 'owner_closed', path: successor.path, lane: { laneId: 4, laneEpoch: 1 } },
  ])
})
it.each(['ordinary', 'spare'] as const)('claims the old lane before a reentrant %s renewal trace', async (renewal) => {
  const old = { laneId: 2, laneEpoch: 1 }
  const next = { laneId: 3, laneEpoch: 2 }
  const covering = renewal === 'ordinary' ? { laneId: 1, laneEpoch: 0 } : next
  const reciprocal: Array<Promise<void> | undefined> = []
  const f = fixture(undefined, (stage, lane) => {
    if (stage === 'turn_path_closed' && lane?.laneId === old.laneId) reciprocal.push(f.retireLaneIfCovered(covering))
  })
  f.step(0); f.reply()
  f.attempts[0]!.finish({ type: 'admitted', lane: old })
  await settle()
  if (renewal === 'spare') f.available(old.laneId)
  f.step(46_000); f.reply()
  await settle()
  if (renewal === 'spare') {
    expect(reciprocal).toEqual([])
    f.attempts[1]!.finish({ type: 'admitted', lane: next })
    await settle()
  }
  expect(reciprocal).toEqual([undefined])
  expect(f.released).toEqual([old.laneId])
  await f.manager.reset()
})

it('keeps fallback idle under sink pressure and bounds retryable demand', () => {
  const f = fixture()
  f.step(0, { ...network, networkWaitingBytes: 0, capacityWaitingBytes: 1 })
  f.step(6000, { ...network, networkWaitingBytes: 0, capacityWaitingBytes: 1 })
  expect(f.requests).toHaveLength(0)
  f.step(0)
  f.reply('retry_later')
  for (const delay of [2000, 10_000, 30_000]) {
    f.step(delay)
    f.reply('retry_later')
  }
  f.step(60_000); f.reply('retry_later')
  f.step(30_000); f.reply('retry_later')
  f.step(60_000)
  expect(f.requests.map((d) => d.mode)).toEqual(['parallel', 'parallel', 'all', 'all', 'all', 'all'])
})

it.each([1000, 1001])('measures five seconds of completed blocks with %ims sampling', (tick) => {
  for (const [blocks, wanted] of [[(i: number) => Math.floor(i / 2.5), 'all'], [(i: number) => Math.floor(i / 2) * 4, 'parallel']] as const) {
    const pressure = new TURNDeliveryPressure()
    for (let i = 0; i <= 10; i++) {
      expect(pressure.observe(i * tick, { ...network, usefulBytes: blocks(i) * MiB })).toBe(i * tick < 5000 ? 'parallel' : wanted)
    }
  }
})

it('keeps same-tick bytes for the next advancing observation and clears pressure under sink backpressure', () => {
  const pressure = new TURNDeliveryPressure()
  const delivered = { ...network, usefulBytes: MiB }
  pressure.observe(0, network)
  pressure.observe(1000, network)
  pressure.observe(1000, delivered)
  pressure.observe(2000, delivered)
  expect(pressure.observe(4000, delivered)).toBe('parallel')
  expect(pressure.observe(5000, delivered)).toBe('all')
  expect(pressure.observe(8000, { ...delivered, networkWaitingBytes: 0, capacityWaitingBytes: 1 })).toBeUndefined()
  expect(pressure.observe(20_000, delivered)).toBe('parallel')
})

it('gives fallback a fresh budget after parallel failures and waits for an outstanding full request', () => {
  const f = fixture()
  let usefulBytes = 0
  f.step(0)
  f.reply('retry_later')
  for (const delay of [2000, 10_000, 30_000]) {
    usefulBytes += delay * 4096
    f.step(delay, { ...network, usefulBytes })
    f.reply('retry_later')
  }
  f.step(3000, { ...network, usefulBytes })
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'parallel', 'parallel', 'parallel', 'all'])

  const pending = fixture()
  pending.step(0)
  pending.step(3000)
  expect(pending.requests).toHaveLength(1)
  pending.step(5000)
  expect(pending.requests.map(r => r.mode)).toEqual(['parallel', 'all'])
  pending.reply('retry_later', [], 0n, pending.requests[0])
  pending.step(1000)
  expect(pending.requests).toHaveLength(2)
})

it('admits partial grants immediately and retries missing services only under eligible pressure', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', ['home'], 0n)
  f.attempts[0]!.finish({ type: 'admitted', lane: { laneId: 2, laneEpoch: 1 } })
  await settle()
  f.step(3000)
  f.reply('partial_retryable', ['home', 'extra'], 0n)
  expect(f.attempts).toHaveLength(2)
  f.attempts[1]!.finish({ type: 'admitted', lane: { laneId: 3, laneEpoch: 1 } })
  await settle()
  f.step(2000, { ...network, networkWaitingBytes: 0 })
  expect(f.requests).toHaveLength(2)
  f.step(0)
  f.step(3000)
  expect(f.requests.map(r => r.mode)).toEqual(['parallel', 'all', 'all'])
  f.reply('ok', ['home', 'extra', 'fallback'], 0n)
  expect(f.attempts).toHaveLength(3)
  await f.manager.reset()
})

it.each(['detached', 'new epoch'])('keeps the last working lane when its replacement is %s at handoff', async (loss) => {
  const f = fixture()
  const old = { laneId: 2, laneEpoch: 1 }, next = { laneId: 3, laneEpoch: 2 }
  f.step(0); f.reply()
  f.attempts[0]!.finish({ type: 'admitted', lane: old })
  await settle()
  f.available(old.laneId)
  f.step(46_000); f.reply()
  const spare = f.attempts[1]!
  expect(spare.ordinal.peerSlot).not.toBe(f.attempts[0]!.ordinal.peerSlot)
  spare.finish({ type: 'admitted', lane: next })
  if (loss === 'detached') f.manager.detached(spare.path, next)
  else f.epochs.set(next.laneId, next.laneEpoch + 1)
  await settle()
  expect(f.released).toEqual([next.laneId])
  expect(f.traces.filter(t => t.stage === 'turn_path_admitted')).toHaveLength(1)
  f.step(2000)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
  await f.manager.reset()
})

it('suppresses admission when an old-lane withdrawal callback invalidates its successor', async () => {
  const old = { laneId: 2, laneEpoch: 1 }
  const next = { laneId: 3, laneEpoch: 2 }
  const f = fixture(async removed => {
    if (removed.laneId === old.laneId) {
      f.available()
      f.manager.detached(f.attempts[1]!.path, next)
    }
  })
  f.step(0); f.reply()
  f.attempts[0]!.finish({ type: 'admitted', lane: old })
  await settle()
  f.available(old.laneId)
  f.step(46_000); f.reply()
  f.attempts[1]!.finish({ type: 'admitted', lane: next })
  await settle()
  expect(f.traces.filter(t => t.stage === 'turn_path_admitted').map(t => t.lane)).toEqual([old])
  expect(f.released).toEqual([old.laneId, next.laneId])
  await f.manager.reset()
  const leases = Array.from({ length: 8 }, () => f.slots.acquire())
  leases.forEach(lease => lease.close())
})

it('reuses the ordinary slot when the only available lane belongs to another path', async () => {
  const f = fixture()
  f.step(0); f.reply()
  const old = { laneId: 2, laneEpoch: 1 }
  f.attempts[0]!.finish({ type: 'admitted', lane: old })
  await settle()
  f.available(1)
  f.step(46_000); f.reply()
  await settle()
  expect(f.attempts[1]!.ordinal).toEqual({ peerSlot: f.attempts[0]!.ordinal.peerSlot, attemptSequence: 2n })
  expect(f.released).toEqual([old.laneId])
  await f.manager.reset()
})

it('drains admitted paths once across resets and resumes TURN on a subsequent content sample', async () => {
  const gate = deferred<void>()
  const f = fixture(lane => lane.laneId === 2 ? gate.promise : Promise.resolve())
  f.step(0); f.reply()
  f.attempts[0]!.finish({ type: 'admitted', lane: { laneId: 2, laneEpoch: 1 } })
  await settle()
  f.available(2)
  f.step(46_000); f.reply()
  f.attempts[1]!.finish({ type: 'admitted', lane: { laneId: 3, laneEpoch: 2 } })
  await settle()
  const resetting = f.manager.reset()
  expect(f.manager.reset()).toBe(resetting)
  const count = f.requests.length, admitted = f.traces.filter(t => t.stage === 'turn_path_admitted').length
  f.available(1)
  f.step(4000)
  expect(f.requests).toHaveLength(count)
  gate.resolve()
  await resetting
  expect(f.manager.settlingUntil).toBe(0)
  expect(f.traces.filter(t => t.stage === 'turn_path_admitted')).toHaveLength(admitted)
  expect(f.released).toEqual([2, 3])
  f.step(1000)
  expect(f.requests).toHaveLength(count + 1)
  expect(f.requests.at(-1)?.mode).toBe('parallel')
  await f.manager.reset()
})

it('holds the slot of an unpublished result through cancellation cleanup', async () => {
  const gate = deferred<void>()
  const f = fixture(() => gate.promise)
  f.step(0); f.reply()
  const resetting = f.manager.reset()
  f.attempts[0]!.finish({ type: 'admitted', lane: { laneId: 2, laneEpoch: 1 } })
  await settle()
  const otherSlots = Array.from({ length: 7 }, () => f.slots.acquire())
  expect(f.slots.tryAcquire()).toBeUndefined()
  expect(f.released).toEqual([2])
  gate.resolve()
  await resetting
  const freed = f.slots.acquire()
  expect(freed.next().peerSlot).toBe(f.attempts[0]!.ordinal.peerSlot)
  for (const lease of [...otherSlots, freed]) lease.close()
})

it('frees exhausted service places and slots for a new fallback while ignoring repeated dead service grants', async () => {
  const f = fixture()
  const failed = ['a', 'b', 'c', 'd']
  f.step(0); f.reply('ok', failed)
  for (const attempt of f.attempts) attempt.finish({ type: 'lifecycle-cancelled', owner: 'last-activation' })
  await settle()
  let usefulBytes = 0
  for (const delay of [2000, 10_000, 30_000]) {
    const count = f.requests.length
    usefulBytes += delay * 4096
    f.step(delay, { ...network, usefulBytes })
    const targeted = f.requests.slice(count)
    expect(targeted.map(r => r.serviceIds[0])).toEqual(failed)
    for (const request of targeted) f.reply('retry_later', [], 0n, request)
  }
  const leases = Array.from({ length: 8 }, () => f.slots.acquire())
  leases.forEach(lease => lease.close())
  f.step(3000, { ...network, usefulBytes })
  expect(f.requests.at(-1)).toMatchObject({ mode: 'all', serviceIds: [] })
  f.reply('ok', ['a', 'b', 'c', 'fallback'])
  expect(f.attempts).toHaveLength(5)
  await f.manager.reset()
})

it('correlates targeted refresh and detachment with the TURN lane and caps nonstatic grant TTL', async () => {
  const f = fixture()
  f.step(0); f.reply('ok', ['home'], 1n << 63n)
  const first = f.attempts[0]!, lane = { laneId: 2, laneEpoch: 1 }
  first.finish({ type: 'admitted', lane })
  await settle()
  f.step(86_400_000 - 30_000, { ...network, usefulBytes: 99_000 * MiB })
  expect(f.traces.find(t => t.stage === 'turn_demand_sent')).toEqual({ stage: 'turn_demand_sent' })
  const grantId = f.traces.find(t => t.stage === 'turn_path_admitted')?.grantId
  expect(grantId).toBeTruthy()
  expect(f.traces.at(-1)).toEqual({ stage: 'turn_refresh_requested', grantId, path: first.path, lane })
  f.reply('retry_later')
  expect(f.traces.at(-1)).toEqual({ stage: 'turn_grants_received', path: first.path, lane })
  f.manager.detached(first.path, lane)
  expect(f.traces.at(-1)).toEqual({ stage: 'turn_path_closed', reason: 'lane_lost', grantId, path: first.path, lane })
  await f.manager.reset()
})

it('keeps backing off and exhausts a flapping TURN path that never delivers authenticated content', async () => {
  const f = fixture()
  let usefulBytes = 0
  const advance = (elapsed: number) => {
    usefulBytes += elapsed * 4096
    f.step(elapsed, { ...network, usefulBytes })
  }
  advance(0)
  f.reply('ok', ['home'], 60_000n)

  let epoch = 1
  for (const delay of [2000, 10_000, 30_000]) {
    const lane = { laneId: 2, laneEpoch: epoch++ }
    const attempt = f.attempts.at(-1)!
    attempt.finish({ type: 'admitted', lane })
    await settle()
    advance(1000)
    f.manager.detached(attempt.path, lane)

    const before = f.requests.length
    advance(delay - 1)
    expect(f.requests).toHaveLength(before)
    advance(1)
    expect(f.requests).toHaveLength(before + 1)
    expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
    f.reply('ok', ['home'], 60_000n)
    await settle()
  }

  const finalLane = { laneId: 2, laneEpoch: epoch }
  const finalAttempt = f.attempts.at(-1)!
  finalAttempt.finish({ type: 'admitted', lane: finalLane })
  await settle()
  f.manager.detached(finalAttempt.path, finalLane)

  const exhaustedRequests = f.requests.length
  advance(60_000)
  expect(f.requests).toHaveLength(exhaustedRequests)
  // Exhausting the undelivered service releases its slot for subsequent paths.
  const leases = Array.from({ length: 8 }, () => f.slots.acquire())
  leases.forEach(lease => lease.close())
  await f.manager.reset()
})

it('resets retry backoff once a recovered TURN lane proves block delivery', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', ['home'], 60_000n)
  const first = f.attempts[0]!
  const lane1 = { laneId: 2, laneEpoch: 1 }
  first.finish({ type: 'admitted', lane: lane1 })
  await settle()
  f.manager.detached(first.path, lane1)

  f.step(2000)
  f.reply('ok', ['home'], 60_000n)
  const second = f.attempts[1]!
  const lane2 = { laneId: 2, laneEpoch: 2 }
  second.finish({ type: 'admitted', lane: lane2 })
  await settle()

  // Delivery confirmation clears retry debt even if the content queue is momentarily quiet.
  f.deliver(lane2)
  f.step(1000, { ...network, queuedBytes: 0, queuedBlocks: 0, networkWaitingBytes: 0, unfinishedBytes: 0 })
  f.manager.detached(second.path, lane2)

  const before = f.requests.length
  f.step(1999)
  expect(f.requests).toHaveLength(before)
  f.step(1)
  expect(f.requests).toHaveLength(before + 1)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
  await f.manager.reset()
})

it('does not let delivery on an outgoing live lane clear refresh backoff', async () => {
  const f = fixture()
  let usefulBytes = 0
  const advance = (elapsed: number) => {
    usefulBytes += elapsed * 4096
    f.step(elapsed, { ...network, usefulBytes })
  }
  advance(0)
  f.reply('ok', ['home'], 60_000n)
  const first = f.attempts[0]!
  const lane1 = { laneId: 2, laneEpoch: 1 }
  first.finish({ type: 'admitted', lane: lane1 })
  await settle()
  f.manager.detached(first.path, lane1)

  advance(2000)
  f.reply('ok', ['home'], 60_000n)
  const second = f.attempts[1]!
  const lane2 = { laneId: 2, laneEpoch: 2 }
  second.finish({ type: 'admitted', lane: lane2 })
  await settle()

  // lane2 is still awaiting delivery when TTL refresh hits and fails with retry_later (10s backoff).
  advance(46_000)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['home'])
  f.reply('retry_later')
  const count = f.requests.length

  // Delivering on the outgoing lane must not wipe out the refresh backoff.
  f.deliver(lane2)
  advance(9999)
  expect(f.requests).toHaveLength(count)
  advance(1)
  expect(f.requests).toHaveLength(count + 1)
  await f.manager.reset()
})

it.each([3000, 10_000, 37_000])('re-evaluates a late renewal and preserves its original deadlines after %i ms', async wait => {
  const { f, lose } = await activeFallback()
  f.step(1000, { ...network, usefulBytes: 4 * MiB })
  const request = f.requests.at(-1)!
  expect(request.serviceIds).toEqual(['backup'])
  lose()
  f.step(2000, { ...network, usefulBytes: 12 * MiB })
  f.reply('ok', ['backup'], 30_000n, request, undefined, 10_000n, ['backup'])
  expect(f.attempts).toHaveLength(1)
  expect(f.slots.available).toBe(8)
  expect(f.traces.at(-1)?.stage).toBe('turn_grant_deferred')
  const count = f.requests.length
  f.step(wait, blocked)
  if (wait < 10_000) {
    expect(f.attempts).toHaveLength(2)
    expect(f.attempts[1]!.grant).toMatchObject({ validForMs: 27_000n, renewAfterMs: 7000n })
    f.attempts[1]!.finish({ type: 'admitted', lane: { laneId: 3, laneEpoch: 1 } })
    await settle()
    f.step(10_000 - wait - 1, blocked)
    expect(f.requests).toHaveLength(count)
    f.step(1, blocked)
  } else {
    expect(f.attempts).toHaveLength(1)
  }
  expect(f.requests).toHaveLength(count + 1)
  expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
  await f.manager.reset()
})

it('admits only parallel capacity from a late mixed reply until delivery stalls again', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [])
  f.step(3000)
  const fast = { ...network, usefulBytes: 16 * MiB }
  f.advance(1000, fast)
  f.reply('ok', ['backup', 'parallel'], 0n, undefined, undefined, 0n, ['backup'])
  expect(f.attempts.map(a => a.grant.serviceId)).toEqual(['parallel'])
  f.step(3000, fast)
  expect(f.attempts).toHaveLength(2)
  expect(f.requests).toHaveLength(2)
  await f.manager.reset()
})

it('keeps parallel quota rechecks and retries from reissuing an exhausted fallback', async () => {
  const f = fixture()
  f.step(0)
  f.reply('ok', [], 0n, undefined, { parallelMs: 60_000n, fallbackMs: 0n })
  f.step(3000)
  f.reply('ok', ['backup'], 0n, undefined, { parallelMs: 57_000n, fallbackMs: 0n }, 0n, ['backup'])
  f.attempts[0]!.finish({ type: 'lifecycle-cancelled', owner: 'last-activation' })
  await settle()
  for (const wait of [2000, 10_000, 30_000]) {
    f.step(wait)
    expect(f.requests.at(-1)?.serviceIds).toEqual(['backup'])
    f.reply('retry_later')
  }
  f.step(15_000)
  f.reply('retry_later')
  f.step(2000)
  expect(f.requests.slice(-2).map(r => r.mode)).toEqual(['parallel', 'parallel'])
  await f.manager.reset()
})

it('holds a late grant during sink backpressure and discards it when the download ends', async () => {
  const f = fixture()
  f.step(0)
  f.advance(1000, { ...blocked, capacityWaitingBytes: 1 })
  f.reply('ok', ['home'])
  expect(f.attempts).toHaveLength(0)
  expect(f.slots.available).toBe(8)
  await f.manager.reset()
  f.step(1000, blocked)
  expect(f.attempts).toHaveLength(0)
  expect(f.requests).toHaveLength(1)
  await f.manager.reset()
})
