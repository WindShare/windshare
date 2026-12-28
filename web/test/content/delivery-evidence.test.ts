import { assert, describe, expect, it } from 'vitest'
import scenarios from '../../../testdata/transfer/delivery.json'
import { FileGeometry } from '../../src/content/geometry'
import { BlockReceiveWindow } from '../../src/content/scheduling/receive-window'
import { DeliverySamples } from '../../src/content/scheduling/delivery-samples'
import { ContentAdmissions } from '../../src/content/scheduling/admission'
import { SchedulingDiagnostics } from '../../src/content/scheduling/observation'
import {
  EVIDENCE_LIFETIME_MILLISECONDS, INITIAL_BLOCK_MILLISECONDS, estimateForRanking, requestCost,
} from '../../src/content/scheduling/completion'
import { ContentAllocation, orderedContentLanes, selectRescue, type ContentLane, type ContentWork } from '../../src/content/scheduling/selection'
import { compareFrontier } from '../../src/content/scheduling/frontier'
import { rescueDecision } from '../../src/content/scheduling/exploration'
import { LanePerformance } from '../../src/content/scheduling/performance'
import { LaneSampling } from '../../src/content/scheduling/sampling'

const MIB = 1024 * 1024
const descriptor = {
  shareInstance: new Uint8Array(16), shareInstanceId: 'share', fileId: new Uint8Array(16), fileIdText: 'file',
  fileRevision: new Uint8Array(16), fileRevisionText: 'revision', exactSize: BigInt(MIB * 16),
  geometry: new FileGeometry(BigInt(MIB * 16), BigInt(MIB)),
}
const work: ContentWork = {
  demand: { descriptor, leaseId: new Uint8Array(16), localBlockIndex: 0n },
  routes: { active: true, allows: () => true, assertActive() {}, subscribe: () => () => {} },
  signal: new AbortController().signal, priority: 'download', position: () => ({ distance: 0n, followingBytes: 0 }),
}
function lane(id: number, route: ContentLane['route'], now: () => number): ContentLane {
  return { lane: { id, async fetchBlock() { throw new Error('Selection cannot fetch') } }, laneEpoch: 0, route,
    performance: new LanePerformance(), sampling: new LaneSampling(), receive: new BlockReceiveWindow(now),
    unsubscribeReceive() {}, inflight: 0, failed: false }
}

describe('delivery scenarios shared with native receivers', () => {
  it('retains the first credit wait after the available alternative retires', async () => {
    const r = scenarios.frontier
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const stream = direct.receive.tryAcquire(2 * scenarios.fragmentBytes)!
    now += r.firstMs; stream.receive(scenarios.fragmentBytes)
    now += r.gapMs; stream.receive(scenarios.fragmentBytes); stream.close()
    const warm = relay.receive.tryAcquire(r.smallBytes)!
    now += r.smallMs; warm.complete(); warm.close()
    const first = relay.receive.tryAcquire(r.smallBytes)!
    const second = relay.receive.tryAcquire(r.smallBytes)!
    now += r.smallMs; first.complete(); first.close()
    now += r.smallMs; second.complete(); second.close()
    const backlog = direct.receive.tryAcquire(r.blockBytes)!
    const lanes = [direct, relay]
    const diagnostics = new SchedulingDiagnostics({ schedulingTraceEnabled: () => true })
    const admissions = new ContentAdmissions(() => lanes, () => now, diagnostics)
    const pending = admissions.request(work, work.signal, () => true)
    await Promise.resolve()
    now += 50
    lanes.pop()
    backlog.close()
    admissions.wake()
    const admission = await pending
    expect(admission.lane).toBe(direct)
    expect(admission.frontier).toBeUndefined()
    expect(admission.firstCreditWait).toMatchObject({
      afterMilliseconds: 0, laneId: 1, availableLaneId: 2,
      frontier: { basis: 'reply-spacing', rankedLaneId: 2 },
    })
    expect(admission.permit.admission.waitedMilliseconds).toBe(50)
    admission.close('cancelled')
  })

  it.each([
    ['superseded', 0, 'probe'],
    ['superseded', 1, 'content'],
    ['cancelled', 0, 'content'],
    ['failed', 0, 'content'],
  ] as const)('settles %s after %i bytes before assigning later read-ahead', async (outcome, received, purpose) => {
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const admissions = new ContentAdmissions(() => [direct, relay], () => now)
    const first = await admissions.request(work, work.signal, path => path === relay)
    now += 10
    if (received) first.permit.receive(received)
    first.close(outcome)

    const active = await admissions.request(work, work.signal, path => path === direct)
    now += 10; active.permit.receive(MIB / 4)
    now += 10; active.permit.receive(MIB / 4)
    const later = { ...work, position: () => ({ distance: 2n, followingBytes: MIB * 13 }), demand: { ...work.demand, localBlockIndex: 2n } }
    const next = await admissions.request(later, work.signal, () => true)
    expect(next.purpose).toBe(purpose)
    next.close('cancelled')
    active.close('cancelled')
  })

  it('keeps a newer cooldown when an older request settles late and another loses before receipt', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const older = window.tryAcquire(MIB)!
    now += 10; older.receive(MIB)
    const newer = window.tryAcquire(MIB)!
    now += 10; newer.close('cancelled')
    older.close('completed')
    window.tryAcquire(MIB)!.close('superseded')
    expect(window.probeCooldownStart).toBe(10)
  })

  it('protects the frontier and learns bulk capacity from a different block after a small reply', () => {
    const r = scenarios.frontier
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const stream = (path: ContentLane, gap: number) => {
      const receipt = path.receive.tryAcquire(2 * scenarios.fragmentBytes)!
      now += r.firstMs; receipt.receive(scenarios.fragmentBytes)
      now += gap; receipt.receive(scenarios.fragmentBytes)
      receipt.close()
    }
    stream(direct, r.gapMs)
    relay.performance.begin(now, r.smallBytes)
    const small = relay.receive.tryAcquire(r.smallBytes)!
    now += r.smallMs; small.complete(); small.close()
    relay.performance.complete(now, r.smallBytes, true)
    const allocator = new ContentAllocation()
    const choose = (path: ContentLane, task: ContentWork = work) => {
      const selected = allocator.select([task], [path, relay], now, () => true)
      return selected.kind === 'dispatch' && [selected.assignment.lane.lane.id, selected.assignment.purpose]
    }
    expect(choose(direct)).toEqual([1, 'content'])
    expect(choose(direct, { ...work, priority: 'preview' })).toEqual([1, 'content'])
    const exactSize = BigInt(r.smallBytes * 1.5)
    const nearby = { ...descriptor, exactSize, geometry: new FileGeometry(exactSize, BigInt(r.blockBytes)) }
    expect(choose(direct, { ...work, demand: { ...work.demand, descriptor: nearby } })).toEqual([2, 'content'])
    // The queue outlasts startup but drains inside a speculative
    // reservation. A timed pair can still establish a faster path.
    const withQueue = () => {
      const pending = direct.receive.tryAcquire(3 * scenarios.fragmentBytes)!
      expect(direct.receive.available).toBe(true)
      const selected = choose(direct)
      pending.close()
      return selected
    }
    expect(withQueue()).toEqual([1, 'content'])
    for (const pair of r.pairs) {
      const first = relay.receive.tryAcquire(r.smallBytes)!
      const second = relay.receive.tryAcquire(r.smallBytes)!
      now += r.smallMs; first.complete(); first.close()
      now += pair.spacingMs; second.complete(); second.close()
      expect(choose(direct)).toEqual([pair.useRelay ? 2 : 1, 'content'])
      expect(withQueue()).toEqual([pair.useRelayWhenQueued ? 2 : 1, 'content'])
      expect(relay.receive.load().sample.kind).toBe('response')
      // With a whole block ahead, even a slower alternative can finish first.
      const backlog = direct.receive.tryAcquire(r.blockBytes)!
      expect(choose(direct)).toEqual(pair.waitForCredit ? false : [2, 'content'])
      backlog.close()
    }
    const slow = lane(3, 'direct', () => now)
    stream(slow, r.slowGapMs)
    expect(choose(slow)).toEqual([2, 'content'])

    const fast = lane(4, 'direct', () => now)
    stream(fast, r.fastGapMs)
    const active = fast.receive.tryAcquire(r.blockBytes)!
    fast.inflight++
    allocator.started(work, 'content', now)
    const later = { ...work, demand: { ...work.demand, localBlockIndex: 1n },
      position: () => ({ distance: 1n, followingBytes: MIB * 14 }) }
    const tail = { ...later, position: () => ({ distance: 1n, followingBytes: 0 }) }
    expect(choose(fast, tail)).toEqual([4, 'content'])
    expect(choose(fast, { ...tail, position: () => ({ distance: 1n, followingBytes: 1 }) })).toEqual([4, 'content'])
    expect(choose(fast, later)).toEqual([2, 'probe'])
    allocator.started(later, 'probe', now)
    allocator.completed(later)
    expect(choose(fast, later)).not.toEqual([2, 'probe'])
    active.close()
    allocator.completed(work)
    stream(relay, r.fastGapMs)
    expect(choose(direct)).toEqual([2, 'content'])
  })

  it('keeps the frontier on a measured relay while a cheaper direct reply can take read-ahead', () => {
    const r = scenarios.frontier
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const stream = relay.receive.tryAcquire(2 * scenarios.fragmentBytes)!
    now += r.firstMs; stream.receive(scenarios.fragmentBytes)
    now += r.slowGapMs; stream.receive(scenarios.fragmentBytes); stream.close()
    const measured = now
    const reply = direct.receive.tryAcquire(r.smallBytes)!
    now += r.smallMs; reply.complete(); reply.close()
    const allocator = new ContentAllocation()
    const choose = (task: ContentWork) => {
      const selected = allocator.select([task], [direct, relay], now, () => true)
      return selected.kind === 'dispatch' && selected.assignment.lane
    }
    expect(choose({ ...work, position: () => ({ distance: 1n, followingBytes: MIB * 14 }) })).toBe(direct)
    expect(choose(work)).toBe(relay)
    now = measured + EVIDENCE_LIFETIME_MILLISECONDS + 1
    expect(choose(work)).toBe(direct)
  })
})

describe('response timing and queue comparisons', () => {
  const frontier = { position: 'frontier', bytes: MIB } as const

  it('bounds a wait for stream evidence by the original dispatch time and lets other work proceed', () => {
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const warm = direct.receive.tryAcquire(4096)!
    now += 20; warm.complete(); warm.close()
    const other = relay.receive.tryAcquire(4096)!
    now += 40; other.complete(); other.close()
    const a = relay.receive.tryAcquire(4096)!
    const b = relay.receive.tryAcquire(4096)!
    now += 40; a.complete(); a.close()
    now += 10; b.complete(); b.close()

    const stream = direct.receive.tryAcquire(128_000)!
    const allocator = new ContentAllocation()
    const choose = (...items: ContentWork[]) => allocator.select(items, [direct, relay], now, () => true)
    const deadline = now + INITIAL_BLOCK_MILLISECONDS
    expect(choose(work)).toEqual({ kind: 'deadline', at: deadline })
    const small = { ...descriptor, exactSize: 4096n, geometry: new FileGeometry(4096n, BigInt(MIB)) }
    const sibling = { ...work, demand: { ...work.demand, descriptor: small } }
    const ready = choose(work, sibling)
    expect(ready.kind === 'dispatch' && ready.assignment.work).toBe(sibling)
    now = deadline - 1
    expect(choose(work)).toEqual({ kind: 'deadline', at: deadline })
    now = deadline
    const expired = choose(work)
    expect(expired.kind === 'dispatch' && expired.assignment.lane).toBe(relay)
    stream.close()
  })

  it.each([
    { name: 'the later payload spans the interval', started: 0, first: 45, timed: true },
    { name: 'completion order is reversed', started: -1, first: 45 },
    { name: 'the prefix arrived before the interval', started: 0, first: 35 },
    { name: 'dispatch explains the spacing', started: 10, first: 45 },
    { name: 'dispatch explains most of the spacing', started: 9, first: 45 },
    { name: 'a third response shares the interval', started: 0, first: 45, interleaved: true },
  ])('separates receive credit from delivery pace when $name', ({ started, first, timed, interleaved }) => {
    const samples = new DeliverySamples()
    const small = 1024, large = 80 * 1024, fragment = 64 * 1024
    const prefix = () => samples.first(first, started, fragment, false)
    if (first < 40) prefix()
    samples.first(40, 0, small, first < 40)
    samples.delivered(40, 0, 40, small)
    if (first > 40) prefix()
    if (interleaved) samples.first(47, 0, small, true)
    samples.continuation(50, large - fragment, first - started, !interleaved)
    samples.delivered(50, started, first, large)
    expect(samples.run?.creditStep).toBe(small)
    const sample = samples.sample(50)
    assert(sample.kind === 'response')
    expect(sample.replyPair).toEqual(timed ? { kind: 'timed', millisecondsPerByte: 10 / large } : undefined)
  })

  it('ages timed and coalesced observations independently of current receive credit', () => {
    const samples = new DeliverySamples()
    const deliver = (started: number, at: number, bytes: number) => {
      samples.first(at, started, bytes, false)
      samples.delivered(at, started, at, bytes)
    }
    const pairAt = (at: number) => {
      const sample = samples.sample(at)
      assert(sample.kind === 'response')
      return sample.replyPair
    }
    deliver(0, 40, 4096)
    deliver(0, 48, 4096)
    // A later one-tick interval may neither replace nor renew this rate.
    deliver(0, 49, 200)
    expect(pairAt(49)).toEqual({ kind: 'timed', millisecondsPerByte: 8 / 4096 })
    // The next reply began later, so dispatch alone explains its spacing.
    deliver(40, 81, 1024)
    expect(pairAt(81)).toEqual({ kind: 'timed', millisecondsPerByte: 8 / 4096 })
    deliver(40, 81, 1024)
    deliver(90, 130, 1024)
    expect(samples.run).toBeUndefined()
    expect(pairAt(130)).toEqual({ kind: 'timed', millisecondsPerByte: 8 / 4096 })
    expect(pairAt(49 + EVIDENCE_LIFETIME_MILLISECONDS)).toEqual({ kind: 'coalesced' })
    expect(pairAt(82 + EVIDENCE_LIFETIME_MILLISECONDS)).toBeUndefined()
  })

  it('ends overlap credit on an isolated reply without renewing frontier evidence', () => {
    const small = 4096, delay = 40
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const warm = window.tryAcquire(small)!
    now += delay; warm.complete(); warm.close()
    const first = window.tryAcquire(small)!, second = window.tryAcquire(small)!
    now += delay; first.complete(); first.close()
    now += 16; second.complete(); second.close()
    const paired = now
    const isolated = window.tryAcquire(small)!
    now += delay; isolated.complete(); isolated.close()
    const load = window.load()
    expect(load.sample.kind).toBe('response')
    expect(requestCost(load.sample, small).startupMilliseconds).toBe(0)
    now = paired + EVIDENCE_LIFETIME_MILLISECONDS + 1
    const later = window.load()
    expect(later.sample.kind).toBe('response')
    const queued = {
      remainingBytes: MIB / 8, reservedMilliseconds: 0,
      sample: { kind: 'service', bytesPerSecond: 3 * MIB / 4, startupMilliseconds: delay, minimumReceiptMilliseconds: delay, firstReceiptMilliseconds: delay },
    } as const
    const fresh = compareFrontier(queued, load, frontier)!
    assert(fresh.basis === 'reply-spacing')
    expect(fresh.current).toBeGreaterThan(EVIDENCE_LIFETIME_MILLISECONDS)
    expect(fresh.current).toBeLessThan(fresh.trial)
    expect(compareFrontier(queued, later, frontier)?.basis).toBe('measured-queue')
    // A queue that covers the bootstrap cap alone still cannot hide startup.
    const shortLead = Math.floor(queued.sample.bytesPerSecond * (INITIAL_BLOCK_MILLISECONDS + delay / 2) / 1000)
    expect(compareFrontier({ ...queued, remainingBytes: shortLead }, later, frontier)?.basis).toBe('measured-queue')
    expect(compareFrontier({ ...queued, remainingBytes: MIB / 4 }, later, frontier)).toBeUndefined()
  })

  it('requires a head start for an incomplete reply to displace a measured queue', () => {
    let now = 0
    const startup = 500
    const window = new BlockReceiveWindow(() => now)
    const small = window.tryAcquire(4096)!
    now += 40; small.complete(); small.close()
    const trial = window.tryAcquire(MIB)!
    now += startup; trial.receive(MIB / 16); trial.close('superseded')

    // The small reply has expired but the interrupted transfer is still recent.
    now += EVIDENCE_LIFETIME_MILLISECONDS - startup + 1
    const load = window.load()
    assert(load.sample.kind === 'response')
    expect(load.sample.response).toBeUndefined()
    expect(estimateForRanking(load, MIB).milliseconds).toBeLessThan(startup)
    const stream = {
      remainingBytes: MIB / 2, reservedMilliseconds: 0,
      sample: { kind: 'service', bytesPerSecond: MIB, startupMilliseconds: 0, minimumReceiptMilliseconds: 0, firstReceiptMilliseconds: 0 },
    } as const
    expect(compareFrontier(stream, load, frontier)?.basis).toBe('measured-queue')
    expect(compareFrontier({ ...stream, remainingBytes: MIB }, load, frontier)).toBeUndefined()
  })

  it('includes stale revalidation cost when comparing a lone reply with a draining queue', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const small = window.tryAcquire(8192)!
    now = 72; small.complete(); small.close()
    const stream = {
      remainingBytes: MIB * 0.375, reservedMilliseconds: 0,
      sample: { kind: 'service', bytesPerSecond: MIB, startupMilliseconds: 20, minimumReceiptMilliseconds: 20, firstReceiptMilliseconds: 20 },
    } as const
    expect(compareFrontier(stream, window.load(), frontier)).toBeUndefined()
    now += EVIDENCE_LIFETIME_MILLISECONDS + 1
    expect(compareFrontier(stream, window.load(), frontier)?.basis).toBe('measured-queue')
  })

  it('limits the prefix comparison to live progress against a timed pair', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const permit = window.tryAcquire(MIB)!
    now = 100; permit.receive(MIB / 16)
    const sample = { kind: 'response', firstReceiptMilliseconds: 40, response: undefined, overlap: undefined } as const
    const lone = { remainingBytes: 0, reservedMilliseconds: 0, sample }
    const paired = { ...lone, sample: { ...sample, replyPair: { kind: 'timed', millisecondsPerByte: 4000 / MIB } } } as const
    const load = window.load()
    expect(load.sample.kind).toBe('response')
    const fresh = compareFrontier(load, paired, frontier)!
    assert(fresh.basis === 'live-prefix')
    expect(fresh.current).toBeLessThan(fresh.trial)
    expect(compareFrontier(load, lone, frontier)).toBeUndefined()
    now += 400
    const silent = compareFrontier(window.load(), paired, frontier)!
    assert(silent.basis === 'live-prefix')
    expect(silent.current).toBeGreaterThan(silent.trial)
    permit.complete()
    expect(compareFrontier(window.load(), paired, frontier)).toBeUndefined()
    permit.close()
  })

  it('uses lane progress for first-receipt races without hiding a silent block', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const older = window.tryAcquire(MIB)!
    now = 50; older.receive(MIB / 4)
    const initial = window.estimateCompletion(MIB)
    const next = window.tryAcquire(MIB)!
    const reservation = { evidence: 'response', milliseconds: INITIAL_BLOCK_MILLISECONDS } as const
    const decide = () => rescueDecision(next.progress(), initial, { reservation, forecast: reservation, unfinishedBytes: 0 })

    now += INITIAL_BLOCK_MILLISECONDS; older.receive(MIB / 4)
    expect(decide()).toBeUndefined()
    now += INITIAL_BLOCK_MILLISECONDS
    expect(decide()).toBe('faster-delivery')
    older.receive(MIB / 4)
    expect(decide()).toBe('no-progress')
    older.close(); next.close()
  })

  it('preserves ranking across lane IDs and can rescue a measured trickle after a capped forecast', () => {
    const r = scenarios.ranking
    for (const id of [1, 2]) {
      let now = 0
      const slow = lane(id, 'application-relay', () => now)
      const fast = lane(3 - id, 'application-relay', () => now)
      const a = slow.receive.tryAcquire(r.replyBytes)!
      const b = fast.receive.tryAcquire(r.replyBytes)!
      now = r.fastMs; b.complete(); b.close()
      now = r.slowMs; a.complete(); a.close()
      expect(orderedContentLanes([slow, fast], work)[0]).toBe(fast)
      const initial = slow.receive.estimateCompletion(r.requestBytes)
      const primary = slow.receive.tryAcquire(r.requestBytes)!
      expect(slow.receive.estimateQueueMilliseconds()).toBe(INITIAL_BLOCK_MILLISECONDS)
      const decide = () => rescueDecision(primary.progress(), initial, fast.receive.rescueCandidate(r.requestBytes))
      now = r.slowMs + r.firstFragmentMs
      primary.receive(scenarios.fragmentBytes)
      expect(decide()).toBeUndefined()
      now = r.slowMs + r.nextFragmentMs
      primary.receive(scenarios.fragmentBytes)
      expect(decide()).toBe('forecast-overdue')
      primary.close()
    }
  })

  it('keeps an earlier first receipt from hiding a late completion', () => {
    const r = scenarios.ranking
    let now = 0
    const slow = lane(1, 'application-relay', () => now)
    const fast = lane(2, 'application-relay', () => now)
    const a = slow.receive.tryAcquire(r.replyBytes)!
    const b = fast.receive.tryAcquire(r.replyBytes)!
    now = r.fastMs
    a.receive(r.replyBytes - 1)
    now++
    b.complete(); b.close()
    now = r.slowMs
    a.receive(1); a.close()
    expect(slow.receive.estimateCompletion(r.requestBytes)).toEqual(fast.receive.estimateCompletion(r.requestBytes))
    expect(orderedContentLanes([slow, fast], work)[0]).toBe(fast)
  })

  it.each(scenarios.bursts)('measures only active continuation time for $name', ({ bytes, count, gapMs, service }) => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const tail = bytes - scenarios.fragmentBytes
    for (let i = 0; i < count; i++) {
      const p = window.tryAcquire(bytes)!
      now += 70; p.receive(scenarios.fragmentBytes)
      now += gapMs; p.receive(tail)
      p.close()
      now += 100
    }
    const { sample } = window.load()
    expect(sample.kind).toBe(service ? 'service' : 'response')
    if (sample.kind === 'service') expect(sample.bytesPerSecond).toBeCloseTo(tail * 1000 / gapMs)
  })
})

describe('delivery evidence from short continuations', () => {
  it('blends short intervals into routing without granting rate authority or preserving old intervals', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const fragment = scenarios.fragmentBytes
    const bytes = fragment + fragment / 2 - 1
    const burst = () => {
      const p = window.tryAcquire(bytes)!
      now += 70; p.receive(fragment)
      now += 3; p.receive(bytes - fragment)
      p.close()
    }
    burst()
    const partial = window.load()
    expect(partial.sample.kind).toBe('response')
    expect(estimateForRanking(partial, bytes).milliseconds).toBeCloseTo(79, 1)
    now += EVIDENCE_LIFETIME_MILLISECONDS / 2
    const tiny = window.tryAcquire(1)!
    now += 70; tiny.complete(); tiny.close()
    now += EVIDENCE_LIFETIME_MILLISECONDS / 2
    burst()
    expect(window.load().sample.kind).toBe('response')
    burst()
    expect(window.load().sample.kind).toBe('service')
  })

  it('keeps a delayed framing-sized tail from dominating the next substantial interval', () => {
    const fragment = scenarios.fragmentBytes
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const burst = (tail: number, gap: number) => {
      const p = window.tryAcquire(fragment + tail)!
      now += 70; p.receive(fragment)
      now += gap; p.receive(tail)
      p.close()
    }
    burst(88, 300)
    burst(fragment / 2 - 1, 3)
    const { sample } = window.load()
    expect(sample.kind === 'service' && sample.bytesPerSecond).toBeGreaterThan(10 * MIB)
  })
})

describe('delivery evidence and allocation', () => {
  it('uses a slower probe only when earlier eligible frontiers make waiting for credit more expensive', () => {
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const stream = direct.receive.tryAcquire(MIB / 8)!
    now = 80; stream.receive(MIB / 16)
    now += 64; stream.receive(MIB / 16); stream.close()
    const warm = relay.receive.tryAcquire(4096)!
    now += 40; warm.complete(); warm.close()
    const first = relay.receive.tryAcquire(4096)!, second = relay.receive.tryAcquire(4096)!
    now += 40; first.complete(); first.close()
    now += 15; second.complete(); second.close()

    const allocator = new ContentAllocation()
    const active = direct.receive.tryAcquire(MIB)!
    direct.inflight++
    allocator.started(work, 'content', now)
    const choose = (bytes: number, eligible: boolean) => {
      const file = { ...descriptor, exactSize: BigInt(bytes), geometry: new FileGeometry(BigInt(bytes), BigInt(MIB)) }
      const earlier = { ...work, demand: { ...work.demand, descriptor: file } }
      return allocator.select([earlier, { ...work }], [direct, relay], now,
        (path, item) => item !== earlier || (path === direct && eligible))
    }
    expect(choose(MIB / 8, true).kind).toBe('blocked')
    expect(choose(MIB, false).kind).toBe('blocked')
    const busy = choose(MIB, true)
    expect(busy.kind === 'dispatch' && busy.assignment.purpose).toBe('probe')
    active.close()
  })

  it('waits for reply spacing when the direct prefix is too slow to confirm the bulk forecast', () => {
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const initialBytes = 2 * scenarios.fragmentBytes
    const initial = direct.receive.tryAcquire(initialBytes)!
    direct.performance.begin(now, initialBytes)
    const small = scenarios.frontier.smallBytes
    const warm = relay.receive.tryAcquire(small)!
    now += 40; warm.complete(); warm.close()
    const first = relay.receive.tryAcquire(small)!
    const next = relay.receive.tryAcquire(small)!
    relay.performance.begin(now, small)
    now += 40; first.complete(); first.close()
    const allocator = new ContentAllocation()
    const choose = (...lanes: ContentLane[]) => allocator.select([work], lanes, now, () => true)
    expect(relay.receive.available).toBe(true)
    expect(choose(direct, relay).kind).toBe('blocked')
    expect(choose(relay).kind).toBe('dispatch')
    now += 8; initial.receive(scenarios.fragmentBytes)
    expect(choose(direct, relay).kind).toBe('blocked')
    now += 8; next.complete(); next.close()
    relay.performance.complete(now, small, true)
    const choice = choose(direct, relay)
    expect(choice.kind === 'dispatch' && choice.assignment.lane).toBe(direct)
    initial.close()
  })

  it('keeps nearby sizes on direct and lets an idle relay serve a small file during a large reservation', () => {
    let now = 0
    const direct = lane(1, 'direct', () => now)
    const relay = lane(2, 'application-relay', () => now)
    const first = direct.receive.tryAcquire(8192)!
    const second = relay.receive.tryAcquire(32768)!
    now = 10; first.complete(); first.close()
    now = 50; second.complete(); second.close()
    const choose = (bytes: number) => {
      const file = { ...descriptor, exactSize: BigInt(bytes), geometry: new FileGeometry(BigInt(bytes), BigInt(MIB)) }
      const task = { ...work, demand: { ...work.demand, descriptor: file } }
      const selected = new ContentAllocation().select([task], [direct, relay], now, () => true)
      return selected.kind === 'dispatch' && selected.assignment.lane
    }
    for (const bytes of [8192, 8193, 12288]) expect(choose(bytes)).toBe(direct)
    const large = direct.receive.tryAcquire(MIB)!
    direct.inflight++
    expect(direct.receive.available).toBe(false)
    expect(choose(4096)).toBe(relay)
    large.close()
  })

  it.each([[65449, 2], [65536, 2], [128000, 0.5]])(
    'uses the complete %i-byte reply across a %d ms gap without inferring bulk capacity', (bytes, gap) => {
      const fragment = 65448
      let now = 0
      const receive = new BlockReceiveWindow(() => now)
      const p = receive.tryAcquire(bytes)!
      now = 10; p.receive(fragment)
      now += gap; p.receive(bytes - fragment + 64); p.close()
      expect(receive.estimateCompletion(bytes)).toEqual({ evidence: 'response', milliseconds: now })
      expect(receive.estimateCompletion(MIB).milliseconds).toBeLessThanOrEqual(INITIAL_BLOCK_MILLISECONDS)
    },
  )

  it('charges only each reservation’s own remaining share even after unrelated receipts', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const seed = receive.tryAcquire(8192)!
    now = 10; seed.complete(); seed.close()
    const small = receive.tryAcquire(8192)!
    const large = receive.tryAcquire(MIB)!
    expect(receive.estimateQueueMilliseconds()).toBe(10 + INITIAL_BLOCK_MILLISECONDS)
    now += 20; small.complete(); small.close()
    expect(receive.estimateQueueMilliseconds()).toBe(INITIAL_BLOCK_MILLISECONDS)
    large.receive(MIB / 2)
    expect(receive.estimateQueueMilliseconds()).toBe(INITIAL_BLOCK_MILLISECONDS / 2)
    expect(large.progress().remaining.milliseconds).toBe(INITIAL_BLOCK_MILLISECONDS / 2)
    large.close()
    expect(receive.estimateQueueMilliseconds()).toBe(0)
  })

  it('prefers a measured rescue to a cheaper overdue trial', () => {
    let now = 0
    const fragment = 65448
    const slow = lane(1, 'direct', () => now)
    const small = lane(2, 'application-relay', () => now)
    const bulk = lane(3, 'turn', () => now)
    const initial = slow.receive.estimateCompletion(MIB)
    const primary = slow.receive.tryAcquire(MIB)!
    const stream = bulk.receive.tryAcquire(128000)!
    now = 50; primary.receive(fragment)
    now = 125; stream.receive(fragment)
    now = 135; stream.receive(128000 - fragment); stream.close()
    now = 150
    const tiny = small.receive.tryAcquire(4096)!
    now = 160; tiny.complete(); tiny.close()
    for (now = 200; now <= 650; now += 150) primary.receive(fragment)
    now = 700
    expect(orderedContentLanes([bulk, small], work)[0]).toBe(small)
    expect(rescueDecision(primary.progress(), initial, small.receive.rescueCandidate(MIB))).toBe('forecast-overdue')
    const choice = selectRescue([slow, small, bulk], work, item => item !== slow,
      item => rescueDecision(primary.progress(), initial, item.receive.rescueCandidate(MIB)))
    expect(choice?.lane).toBe(bulk)
    expect(choice?.reason).toBe('faster-delivery')
    primary.close()
  })
})

describe('streaming measurements and revalidation', () => {
  it('charges a first fragment once while ranking small requests by observed latency', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const fragment = MIB / 16
    const stream = window.tryAcquire(2 * fragment)!
    now = 135; stream.receive(fragment)
    now += 125; stream.receive(fragment); stream.close()
    expect(window.estimateCompletion(fragment).milliseconds).toBe(135)
    expect(window.estimateCompletion(1024).milliseconds).toBeCloseTo(10 + 125 / 64)
    expect(estimateForRanking(window.load(), 1024).milliseconds).toBe(135)
    const tiny = window.tryAcquire(1024)!
    now += 12; tiny.complete(); tiny.close()
    expect(estimateForRanking(window.load(), 1024).milliseconds).toBeCloseTo(12)
    expect(window.load().sample).toMatchObject({ kind: 'service', firstReceiptMilliseconds: 135 })
  })

  it('prices bulk startup from the stream even when a tiny reply arrives sooner', () => {
    let now = 0
    const window = new BlockReceiveWindow(() => now)
    const stream = window.tryAcquire(2 * scenarios.fragmentBytes)!
    now = 52; stream.receive(scenarios.fragmentBytes)
    const small = window.tryAcquire(1024)!
    now += 30; stream.receive(scenarios.fragmentBytes); stream.close()
    small.complete(); small.close()
    expect(window.load().sample).toMatchObject({ kind: 'service', firstReceiptMilliseconds: 52 })
  })

  it('keeps the fast lane and its queue price after an isolated tiny response', () => {
    let now = 0
    const fast = lane(1, 'application-relay', () => now)
    const slow = lane(2, 'application-relay', () => now)
    for (const path of [slow, fast]) {
      const stream = path.receive.tryAcquire(128_000)!
      now += path === fast ? 70 : 370
      stream.receive(65_448)
      now += 5
      stream.receive(62_600)
      stream.close()
    }
    const before = fast.receive.estimateCompletion(200 * 1024)
    const tiny = fast.receive.tryAcquire(152)!
    now += 70
    tiny.receive(200)
    tiny.close()
    expect(fast.receive.estimateCompletion(200 * 1024)).toEqual(before)
    const choice = new ContentAllocation().select([work], [slow, fast], now, () => true)
    expect(choice.kind === 'dispatch' && choice.assignment.lane).toBe(fast)
    const pending = fast.receive.tryAcquire(200 * 1024)!
    expect(fast.receive.estimateQueueMilliseconds()).toBeLessThan(70)
    pending.close()
  })

  it('does not infer service from concurrent single-fragment responses', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const warm = receive.tryAcquire(1024)!
    now = 70
    warm.complete(); warm.close()
    const first = receive.tryAcquire(200)!
    const second = receive.tryAcquire(200)!
    now += 70
    first.complete()
    now++
    second.complete()
    first.close(); second.close()
    const estimate = receive.estimateCompletion(1024)
    expect(estimate.evidence).toBe('response')
    expect(estimate.milliseconds).toBeGreaterThan(70)
    expect(estimate.milliseconds).toBeLessThan(71)
    expect(receive.estimateCompletion(MIB)).toEqual({ evidence: 'response', milliseconds: INITIAL_BLOCK_MILLISECONDS })
    const pending = receive.tryAcquire(MIB)!
    expect(receive.estimateQueueMilliseconds()).toBe(INITIAL_BLOCK_MILLISECONDS)
    expect(receive.tryAcquire(MIB)).toBeUndefined()
    pending.close()
  })

  it('expires service independently while single-fragment responses keep the lane active', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const stream = receive.tryAcquire(128 * 1024)!
    now = 70
    stream.receive(64 * 1024)
    now += 5
    stream.receive(64 * 1024)
    stream.close()
    expect(receive.load().sample.kind).toBe('service')
    now += EVIDENCE_LIFETIME_MILLISECONDS / 2
    const tiny = receive.tryAcquire(200)!
    now += 70
    tiny.complete(); tiny.close()
    now += EVIDENCE_LIFETIME_MILLISECONDS / 2
    expect(receive.load().sample.kind).toBe('response')
    expect(receive.estimateCompletion(200).milliseconds).toBe(70)
    const recheck = receive.tryAcquire(MIB)!
    expect(receive.tryAcquire(MIB)).toBeUndefined()
    recheck.close()
  })

  it('requires an actual timed continuation before pricing service', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const partial = receive.tryAcquire(4096)!
    now = 10
    partial.receive(1024)
    partial.receive(1024)
    now += 100
    partial.complete()
    expect(receive.unfinishedBytes).toBe(0)
    expect(receive.load().sample.kind).toBe('response')
    partial.close()
  })

  it('reduces network work on receipt and excludes newer work from an older attempt', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const first = receive.tryAcquire(MIB)!
    now = 100
    first.receive(MIB / 2)
    expect(receive.estimateCompletion(MIB)).toEqual({ evidence: 'response', milliseconds: INITIAL_BLOCK_MILLISECONDS / 2 + INITIAL_BLOCK_MILLISECONDS })
    const before = first.progress().remaining
    const next = receive.tryAcquire(MIB)!
    expect(first.progress().remaining).toEqual(before)
    expect(receive.unfinishedBytes).toBe(MIB * 1.5)
    now = 200
    first.receive(MIB / 2)
    expect(first.progress().remainingBytes).toBe(0)
    expect(receive.unfinishedBytes).toBe(MIB)
    first.close(); next.close()
    expect(receive.load().reservedMilliseconds).toBe(0)
  })

  it.each([true, false])('admits one revalidation while relearning (previous attempt closed: %s)', closed => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const warm = receive.tryAcquire(MIB)!
    now = 10
    warm.receive(MIB); if (closed) warm.close()
    now += EVIDENCE_LIFETIME_MILLISECONDS + 1
    expect(receive.estimateCompletion(MIB).evidence).toBe('stale-response')
    const first = receive.tryAcquire(MIB)!
    expect(receive.estimateCompletion(MIB).evidence).toBe('unknown')
    expect(receive.tryAcquire(MIB)).toBeUndefined()
    first.close(); warm.close()
  })

  it.each<ContentLane['route']>(['direct', 'application-relay'])(
    'protects the frontier using recent %s evidence despite a numerically cheaper unknown lane', route => {
      let now = 0
      const measured = lane(1, route, () => now)
      const warm = measured.receive.tryAcquire(MIB)!
      now = 200
      warm.receive(MIB); warm.close()
      const pending = measured.receive.tryAcquire(MIB)!
      measured.inflight = 1
      const unknown = lane(2, route === 'direct' ? 'application-relay' : 'direct', () => now)
      expect(measured.receive.estimateCompletion(MIB).milliseconds).toBe(400)
      expect(unknown.receive.estimateCompletion(MIB).milliseconds).toBe(250)
      const selected = new ContentAllocation().select([work], [unknown, measured], now, () => true)
      expect(selected.kind === 'dispatch' && selected.assignment.lane).toBe(measured)
      pending.close()
    },
  )

  it('learns a faster new path from fragments before the first authenticated block', () => {
    let now = 0
    const slow = lane(1, 'application-relay', () => now)
    const warm = slow.receive.tryAcquire(MIB)!
    now = 1000
    warm.receive(MIB); warm.close()
    const fast = lane(2, 'direct', () => now)
    const partial = fast.receive.tryAcquire(MIB)!
    now++
    partial.receive(64 * 1024)
    fast.inflight = 1
    expect(fast.performance.hasSuccessfulSample).toBe(false)
    const selected = new ContentAllocation().select([work], [slow, fast], now, () => true)
    expect(selected.kind === 'dispatch' && selected.assignment.lane).toBe(fast)
    partial.close()
  })

  it('does not give old fast evidence permanent priority over current delivery', () => {
    let now = 0
    const old = lane(1, 'direct', () => now)
    const warm = old.receive.tryAcquire(MIB)!
    now = 10
    warm.receive(MIB); warm.close()
    now += EVIDENCE_LIFETIME_MILLISECONDS + 1
    const current = lane(2, 'application-relay', () => now)
    const recent = current.receive.tryAcquire(MIB)!
    now += 200
    recent.receive(MIB); recent.close()
    const selected = new ContentAllocation().select([work], [old, current], now, () => true)
    expect(selected.kind === 'dispatch' && selected.assignment.lane).toBe(old)
    const revalidation = old.receive.tryAcquire(MIB)!
    old.inflight = 1
    const next = new ContentAllocation().select([work], [old, current], now, () => true)
    expect(next.kind === 'dispatch' && next.assignment.lane).toBe(current)
    expect(old.receive.tryAcquire(MIB)).toBeUndefined()
    revalidation.close()
  })

  it('keeps established streaming capacity through a new response startup', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const first = receive.tryAcquire(MIB)!
    now = 100; first.receive(MIB / 2)
    now = 110; first.receive(MIB / 2); first.close()
    const before = receive.load().sample
    const next = receive.tryAcquire(MIB)!
    now = 210; next.receive(MIB / 2)
    expect(receive.load().sample).toEqual(before)
    now = 310; next.receive(MIB / 4)
    const after = receive.load().sample
    expect(after.kind === 'service' && before.kind === 'service' && after.bytesPerSecond < before.bytesPerSecond).toBe(true)
    next.close()
  })

  it('starts immediately when the only usable route has no evidence', () => {
    const cold = lane(1, 'application-relay', () => 0)
    const selected = new ContentAllocation().select([work], [cold], 0, () => true)
    expect(selected.kind === 'dispatch' && selected.assignment.lane).toBe(cold)
  })

  it('tracks wire completion separately from payload budget and refreshes liveness on trailing framing bytes', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const first = receive.tryAcquire(MIB)!
    now = 100
    first.receive(MIB)
    const beforeTrailing = receive.load().sample
    expect(first.progress()).toMatchObject({ remainingBytes: 0, completed: false, silentMilliseconds: 0 })
    expect(receive.unfinishedBytes).toBe(0)

    now = 160
    expect(first.progress().silentMilliseconds).toBe(60)
    first.receive(128)
    expect(first.progress()).toMatchObject({ remainingBytes: 0, completed: false, silentMilliseconds: 0 })
    expect(receive.unfinishedBytes).toBe(0)
    expect(receive.load().sample).toEqual(beforeTrailing)

    now = 310
    first.receive(64)
    expect(first.progress()).toMatchObject({ remainingBytes: 0, completed: false, silentMilliseconds: 0 })
    expect(receive.load().sample).toEqual(beforeTrailing)

    now = 360
    first.complete()
    expect(first.progress()).toMatchObject({ remainingBytes: 0, completed: true, silentMilliseconds: 50 })
    now = 410
    first.receive(128)
    expect(first.progress()).toMatchObject({ remainingBytes: 0, completed: true, silentMilliseconds: 100 })
    expect(receive.load().sample).toEqual(beforeTrailing)
    first.close()

    const unfragmented = receive.tryAcquire(MIB)!
    now = 510
    unfragmented.complete()
    expect(unfragmented.progress()).toMatchObject({ remainingBytes: 0, completed: true, silentMilliseconds: 0 })
    expect(receive.unfinishedBytes).toBe(0)
    unfragmented.close()

    const aborted = receive.tryAcquire(MIB)!
    expect(aborted.progress().completed).toBe(false)
    aborted.close()
    expect(aborted.progress().completed).toBe(true)
  })

  it('keeps streaming startup protection across trailing framing receipts', () => {
    let now = 0
    const receive = new BlockReceiveWindow(() => now)
    const first = receive.tryAcquire(MIB)!
    now = 100; first.receive(MIB / 2)
    now = 110; first.receive(MIB / 2)
    const established = receive.load().sample
    now = 120
    const next = receive.tryAcquire(MIB)!
    now = 170; first.receive(128)
    expect(receive.load().sample).toEqual(established)
    first.complete(); first.close()

    now = 220; next.receive(MIB / 2)
    expect(receive.load().sample).toEqual(established)
    next.close()
  })
})
