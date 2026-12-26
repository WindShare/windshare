import { describe, expect, it } from 'vitest'
import { FileGeometry } from '../../src/content/geometry'
import { BlockReceiveWindow } from '../../src/content/scheduling/receive-window'
import { EVIDENCE_LIFETIME_MILLISECONDS, INITIAL_BLOCK_MILLISECONDS } from '../../src/content/scheduling/completion'
import { ContentAllocation, selectRescue, type ContentLane, type ContentWork } from '../../src/content/scheduling/selection'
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
  signal: new AbortController().signal, priority: 'download', distance: () => 0n,
}
function lane(id: number, route: ContentLane['route'], now: () => number): ContentLane {
  return { lane: { id, async fetchBlock() { throw new Error('Selection cannot fetch') } }, laneEpoch: 0, route,
    performance: new LanePerformance(), sampling: new LaneSampling(), receive: new BlockReceiveWindow(now),
    unsubscribeReceive() {}, inflight: 0, failed: false }
}

describe('delivery evidence and allocation', () => {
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

  it('skips cheaper small-reply evidence when choosing a faster rescue for a moving frontier', () => {
    let now = 0
    const fragment = 65448
    const slow = lane(1, 'direct', () => now)
    const small = lane(2, 'application-relay', () => now)
    const bulk = lane(3, 'turn', () => now)
    const initial = slow.receive.estimateCompletion(MIB)
    const primary = slow.receive.tryAcquire(MIB)!
    const tiny = small.receive.tryAcquire(4096)!
    const stream = bulk.receive.tryAcquire(128000)!
    now = 50; primary.receive(fragment)
    now = 125; stream.receive(fragment)
    now = 135; stream.receive(128000 - fragment); stream.close()
    now = 160; tiny.complete(); tiny.close()
    for (now = 200; now <= 650; now += 150) primary.receive(fragment)
    now = 700
    expect(small.receive.estimateCompletion(MIB).milliseconds).toBeLessThan(bulk.receive.estimateCompletion(MIB).milliseconds)
    const choice = selectRescue([slow, small, bulk], work, item => item !== slow,
      item => rescueDecision(primary.progress(), initial, item.receive.estimateCompletion(MIB)))
    expect(choice?.lane).toBe(bulk)
    expect(choice?.reason).toBe('faster-delivery')
    primary.close()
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
