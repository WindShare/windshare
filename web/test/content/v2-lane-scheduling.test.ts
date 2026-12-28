import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { FileGeometry } from '../../src/content/geometry'
import { BlockBroker, type BlockPriority } from '../../src/content/broker'
import { LaneSet, type BlockDemand, type BlockLane, type BlockReadObserver, type BlockSchedulingObservation } from '../../src/content/lane-set'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import type { BlockRouteEligibility } from '../../src/content/route-policy'
import { LanePerformance } from '../../src/content/scheduling/performance'
import { completionCost } from '../../src/content/scheduling/completion'
import { LaneRescues, PROBE_INTERVAL_MILLISECONDS } from '../../src/content/scheduling/exploration'
import { SessionRuntimeError } from '../../src/session/runtime-types'

const BLOCK_BYTES = 1024
const BLOCK_COUNT = 96
const descriptor: FileRevisionDescriptor = {
  shareInstance: new Uint8Array(16), shareInstanceId: 'share',
  fileId: new Uint8Array(16), fileIdText: 'file',
  fileRevision: new Uint8Array(16), fileRevisionText: 'revision',
  exactSize: BigInt(BLOCK_BYTES * BLOCK_COUNT),
  geometry: new FileGeometry(BigInt(BLOCK_BYTES * BLOCK_COUNT), BigInt(BLOCK_BYTES)),
}
const routes: BlockRouteEligibility = {
  active: true, allows: () => true, assertActive: () => undefined, subscribe: () => () => undefined,
}
function demand(index = 0n): BlockDemand {
  return { descriptor, leaseId: new Uint8Array(16), localBlockIndex: index }
}
function record(input: BlockDemand): BlockRecord {
  return { descriptor: input.descriptor, localBlockIndex: input.localBlockIndex, data: new Uint8Array(BLOCK_BYTES).fill(Number(input.localBlockIndex)) }
}

/** All requests share a lane's finite bandwidth; more in-flight blocks cannot manufacture capacity. */
class BandwidthLane implements BlockLane {
  readonly id: number
  readonly millisecondsPerBlock: number
  readonly calls: bigint[] = []
  readonly delivered: bigint[] = []
  cancelled = 0
  #tail = 0
  constructor(id: number, millisecondsPerBlock: number) {
    this.id = id
    this.millisecondsPerBlock = millisecondsPerBlock
  }
  fetchBlock(input: BlockDemand, signal: AbortSignal): Promise<BlockRecord> {
    this.calls.push(input.localBlockIndex)
    const due = Math.max(Date.now(), this.#tail) + this.millisecondsPerBlock
    this.#tail = due
    return new Promise((resolve, reject) => {
      const abort = () => { clearTimeout(timer); this.cancelled += 1; reject(signal.reason) }
      const timer = setTimeout(() => {
        signal.removeEventListener('abort', abort)
        this.delivered.push(input.localBlockIndex)
        resolve(record(input))
      }, due - Date.now())
      signal.addEventListener('abort', abort, { once: true })
    })
  }
}
async function download(broker: BlockBroker, count: number, maximumParallel = 8): Promise<bigint[]> {
  const emitted: bigint[] = []
  for await (const slice of broker.readRouteAuthorizedRange(
    descriptor, demand().leaseId, { start: 0n, end: BigInt(BLOCK_BYTES * count) },
    { routes, maximumParallel },
  )) {
    expect(slice.data[0]).toBe(Number(slice.offset / BigInt(BLOCK_BYTES)))
    emitted.push(slice.offset)
  }
  return emitted
}
async function warm(lanes: LaneSet, route: 'direct' | 'application-relay', milliseconds: number): Promise<void> {
  const sample = lanes.fetch(demand(), { ...routes, allows: value => value === route }, new AbortController().signal)
  await vi.advanceTimersByTimeAsync(milliseconds)
  await sample
}

async function downloadFiles(broker: BlockBroker, count: number, priority: BlockPriority = 'download'): Promise<string[]> {
  let next = 0
  const finished: string[] = []
  await Promise.all(Array.from({ length: Math.min(count, 8) }, async () => {
    while (next < count) {
      const file = { ...descriptor, fileIdText: priority + '-' + next++, exactSize: BigInt(BLOCK_BYTES),
        geometry: new FileGeometry(BigInt(BLOCK_BYTES), BigInt(BLOCK_BYTES)) }
      for await (const slice of broker.readRouteAuthorizedRange(
        file, demand().leaseId, { start: 0n, end: file.exactSize }, { routes, priority },
      )) {
        expect(slice.data).toHaveLength(BLOCK_BYTES)
        finished.push(file.fileIdText)
      }
    }
  }))
  return finished
}

describe('independent file allocation', () => {
  beforeEach(() => { vi.useFakeTimers(); vi.setSystemTime(0) })
  afterEach(() => vi.useRealTimers())

  it('learns a lane attached during single-block file downloads and uses its independent capacity', async () => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    const direct = new BandwidthLane(1, 10)
    const relay = new BandwidthLane(2, 15)
    lanes.add(direct, 'direct')
    await warm(lanes, 'direct', 10)
    const broker = new BlockBroker(lanes)
    const started = Date.now()
    let elapsed = 0
    const transfer = downloadFiles(broker, 800).then(files => { elapsed = Date.now() - started; return files })
    await vi.advanceTimersByTimeAsync(100)
    lanes.add(relay, 'application-relay')
    await vi.advanceTimersByTimeAsync(5000)
    const files = await transfer
    expect(files).toHaveLength(800)
    expect(new Set(files).size).toBe(800)
    expect(elapsed).toBeLessThan(5000)
    expect(relay.delivered.length).toBeGreaterThan(100)
    expect(observations.some(value => value.purpose === 'probe' && value.localBlockIndex === 0n)).toBe(true)
    expect(observations.find(value => value.fileId === 'download-0')?.laneId).toBe(direct.id)
    expect(observations.find(value => value.fileId === 'download-1')?.laneId).toBe(direct.id)
    broker.close(); lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('bounds slow-lane exploration across a sustained file batch', async () => {
    const observations: (BlockSchedulingObservation & { at: number })[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push({ ...value, at: Date.now() }) })
    const relay = new BandwidthLane(2, 10_000)
    lanes.add(new BandwidthLane(1, 10), 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const broker = new BlockBroker(lanes)
    const started = Date.now()
    let elapsed = 0
    const transfer = downloadFiles(broker, 1200).then(files => { elapsed = Date.now() - started; return files })
    await vi.advanceTimersByTimeAsync(13_000)
    expect(await transfer).toHaveLength(1200)
    expect(elapsed).toBeLessThan(12_200)
    const probes = observations.filter(value => value.purpose === 'probe')
    expect(probes.length).toBeGreaterThan(0)
    expect(probes.length).toBeLessThanOrEqual(3)
    for (let index = 1; index < probes.length; index += 1) {
      expect(probes[index]!.at - probes[index - 1]!.at).toBeGreaterThanOrEqual(PROBE_INTERVAL_MILLISECONDS)
    }
    expect(probes.every(value => value.pendingBytes === BLOCK_BYTES)).toBe(true)
    expect(relay.cancelled).toBe(probes.length)
    broker.close(); lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('rescues a slow sampled file before it becomes the batch completion tail', async () => {
    const lanes = new LaneSet({ now: Date.now })
    const relay = new BandwidthLane(2, 10_000)
    lanes.add(new BandwidthLane(1, 10), 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const broker = new BlockBroker(lanes)
    let elapsed = 0
    const started = Date.now()
    const transfer = downloadFiles(broker, 8).then(files => { elapsed = Date.now() - started; return files })
    await vi.advanceTimersByTimeAsync(100)
    expect(await transfer).toHaveLength(8)
    expect(elapsed).toBeLessThanOrEqual(100)
    expect(relay.cancelled).toBe(1)
    expect(vi.getTimerCount()).toBe(0)
    await vi.advanceTimersByTimeAsync(PROBE_INTERVAL_MILLISECONDS)
    expect(relay.calls).toHaveLength(1)
    broker.close(); lanes.close()
  })

  it('keeps concurrent preview frontiers on the measured fast path', async () => {
    const lanes = new LaneSet({ now: Date.now })
    const relay = new BandwidthLane(2, 10_000)
    lanes.add(new BandwidthLane(1, 10), 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const broker = new BlockBroker(lanes)
    const transfer = downloadFiles(broker, 16, 'preview')
    await vi.advanceTimersByTimeAsync(160)
    expect(await transfer).toHaveLength(16)
    expect(relay.calls).toHaveLength(0)
    broker.close(); lanes.close()
  })

  it('does not use the only queued file as a probe while another read is active', async () => {
    const lanes = new LaneSet({ now: Date.now })
    const relay = new BandwidthLane(2, 10_000)
    lanes.add(new BandwidthLane(1, 10), 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const active = lanes.fetch(demand(), routes, new AbortController().signal)
    const broker = new BlockBroker(lanes)
    const transfer = downloadFiles(broker, 1)
    await vi.advanceTimersByTimeAsync(20)
    expect(await transfer).toHaveLength(1)
    await active
    expect(relay.calls).toHaveLength(0)
    broker.close(); lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('receiver content allocation', () => {
  beforeEach(() => { vi.useFakeTimers(); vi.setSystemTime(0) })
  afterEach(() => vi.useRealTimers())

  it('reports a queued rescue once when the primary wins before capacity arrives', async () => {
    const scheduled = vi.fn()
    const withdrawn = vi.fn(() => { throw new Error('observer unavailable') })
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: scheduled, onRescueWithdrawn: withdrawn })
    const relay = new BandwidthLane(2, 1)
    lanes.add(new BandwidthLane(1, 900), 'direct', 7)
    lanes.add(relay, 'application-relay')
    let busy = false
    const read = lanes.fetchWork({
      demand: demand(), routes, signal: new AbortController().signal, priority: 'download', position: () => ({ distance: 0n, followingBytes: 0 }),
      capacity: {
        lastServed: () => 0, readiness: () => busy ? 'consumer' : 'ready',
        acquire: () => { busy = true; return () => { busy = false } },
      },
    })
    await vi.advanceTimersByTimeAsync(850)
    expect(withdrawn).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(50)
    expect((await read).data).toHaveLength(BLOCK_BYTES)
    expect(scheduled).toHaveBeenCalledOnce()
    expect(withdrawn).toHaveBeenCalledOnce()
    expect(withdrawn).toHaveBeenCalledWith(expect.objectContaining({
      primaryDispatchSequence: 1, laneId: 1, laneEpoch: 7, rescueTrigger: 'bootstrap-overdue',
      rescueFirstBlocker: 'capacity', cause: 'primary-won',
    }))
    expect(relay.calls).toHaveLength(0)
    expect(busy).toBe(false)
    lanes.close()
  })

  it.each([2, 3])('adds useful capacity from %i lanes by assigning different blocks', async laneCount => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    const paths = Array.from({ length: laneCount }, (_, index) => new BandwidthLane(index + 1, 10 + index * 5))
    paths.forEach((lane, index) => lanes.add(lane, index === 0 ? 'direct' : 'application-relay'))
    const broker = new BlockBroker(lanes)
    let elapsed = 0
    const transfer = download(broker, BLOCK_COUNT).then(offsets => { elapsed = Date.now(); return offsets })
    await vi.advanceTimersByTimeAsync(1500)
    expect(await transfer).toHaveLength(BLOCK_COUNT)
    expect(elapsed).toBeLessThan(laneCount === 2 ? 700 : 580)
    expect(paths.every(path => path.delivered.length > 10)).toBe(true)
    const delivered = paths.flatMap(path => path.delivered)
    expect(new Set(delivered).size).toBe(BLOCK_COUNT)
    expect(delivered).toHaveLength(BLOCK_COUNT)
    broker.close(); lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('gives a newly attached lane an independent block that can finish after a faster lane', async () => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    const direct = new BandwidthLane(1, 10)
    const relay = new BandwidthLane(2, 15)
    lanes.add(direct, 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const broker = new BlockBroker(lanes)
    const transfer = download(broker, BLOCK_COUNT)
    await vi.advanceTimersByTimeAsync(1000)
    await transfer
    const probe = observations.find(value => value.purpose === 'probe')
    expect(probe?.localBlockIndex).toBeGreaterThan(0n)
    expect(relay.delivered).toContain(probe?.localBlockIndex)
    expect(relay.cancelled).toBe(0)
    expect(observations.filter(value => value.laneId === 2 && value.purpose === 'content').length).toBeGreaterThan(10)
    broker.close(); lanes.close()
  })

  it('rescues a slow exploratory block when output reaches it without filling an unbounded window', async () => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    const direct = new BandwidthLane(1, 10)
    const relay = new BandwidthLane(2, 10_000)
    lanes.add(direct, 'direct')
    await warm(lanes, 'direct', 10)
    lanes.add(relay, 'application-relay')
    const broker = new BlockBroker(lanes, { maximumRangeBufferBytes: BLOCK_BYTES * 16 })
    const started = Date.now()
    let elapsed = 0
    const transfer = download(broker, 16, 4).then(value => { elapsed = Date.now() - started; return value })
    await vi.advanceTimersByTimeAsync(500)
    expect(await transfer).toHaveLength(16)
    expect(elapsed).toBeLessThanOrEqual(190)
    expect(relay.cancelled).toBe(1)
    expect(observations.some(value => value.purpose === 'probe' && value.laneId === 2)).toBe(true)
    expect(observations.some(value => value.purpose === 'rescue' && value.laneId === 1)).toBe(true)
    broker.close(); lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('rescues already dispatched slow content when a direct path appears', async () => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    const relay = new BandwidthLane(1, 10_000)
    lanes.add(relay, 'application-relay')
    const read = lanes.fetch(demand(), routes, new AbortController().signal)
    await vi.advanceTimersByTimeAsync(10)
    lanes.add(new BandwidthLane(2, 5), 'direct')
    await warm(lanes, 'direct', 5)
    await vi.advanceTimersByTimeAsync(50)
    await read
    expect(relay.cancelled).toBe(1)
    const rescue = observations.find(value => value.localBlockIndex === 0n && value.purpose === 'rescue')
    expect(rescue?.primaryDispatchSequence).toBe(observations[0]!.dispatchSequence)
    lanes.close()
  })

  it('retries a physically failed independent allocation without failing healthy content', async () => {
    const lanes = new LaneSet({ now: Date.now })
    lanes.add(new BandwidthLane(1, 10), 'direct')
    await warm(lanes, 'direct', 10)
    const failed = vi.fn(async () => { throw new SessionRuntimeError('lane', 'standby disconnected') })
    lanes.add({ id: 2, fetchBlock: failed }, 'application-relay')
    const broker = new BlockBroker(lanes)
    const transfer = download(broker, 16)
    await vi.advanceTimersByTimeAsync(500)
    expect(await transfer).toHaveLength(16)
    expect(failed).toHaveBeenCalledOnce()
    broker.close(); lanes.close()
  })

  it('does not explore forbidden routes or keep timers after caller cancellation', async () => {
    const lanes = new LaneSet({ now: Date.now })
    const relay = new BandwidthLane(2, 5)
    lanes.add(new BandwidthLane(1, 10_000), 'direct')
    lanes.add(relay, 'application-relay')
    const controller = new AbortController()
    const read = lanes.fetch(demand(), { ...routes, allows: route => route === 'direct' }, controller.signal)
    const rejection = expect(read).rejects.toMatchObject({ name: 'AbortError' })
    await vi.advanceTimersByTimeAsync(1000)
    controller.abort(new DOMException('caller stopped', 'AbortError'))
    await rejection
    expect(relay.calls).toEqual([])
    lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('holds lease authority until a canceled losing attempt actually settles', async () => {
    const lanes = new LaneSet({ now: Date.now })
    let finish!: (value: BlockRecord) => void
    let losingSignal!: AbortSignal
    lanes.add({ id: 1, fetchBlock: (_demand, signal) => {
      losingSignal = signal
      return new Promise(resolve => { finish = resolve })
    } }, 'application-relay')
    const read = lanes.fetch(demand(), routes, new AbortController().signal)
    await vi.advanceTimersByTimeAsync(0)
    lanes.add(new BandwidthLane(2, 2), 'direct')
    await warm(lanes, 'direct', 2)
    await vi.advanceTimersByTimeAsync(30)
    await read
    expect(losingSignal.aborted).toBe(true)
    let idle = false
    const barrier = lanes.waitForLeaseIdle(demand().leaseId).then(() => { idle = true })
    await vi.advanceTimersByTimeAsync(0)
    expect(idle).toBe(false)
    finish(record(demand()))
    await barrier
    lanes.close()
  })

  it('isolates observers from content and clears active reads on close', async () => {
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: () => { throw new Error('observer failed') } })
    lanes.add(new BandwidthLane(1, 5), 'direct')
    const read = lanes.fetch(demand(), routes, new AbortController().signal)
    await vi.advanceTimersByTimeAsync(5)
    await expect(read).resolves.toMatchObject({ localBlockIndex: 0n })
    const pending = lanes.fetch(demand(1n), routes, new AbortController().signal)
    const rejected = expect(pending).rejects.toThrow('LaneSet is closed')
    lanes.close()
    await rejected
    expect(vi.getTimerCount()).toBe(0)
  })

  it('counts shared bandwidth once and gives rescue its own bounded budget', () => {
    const performance = new LanePerformance()
    performance.begin(0, BLOCK_BYTES)
    performance.begin(0, BLOCK_BYTES)
    performance.complete(1000, BLOCK_BYTES, true)
    expect(performance.bytesPerSecond).toBe(BLOCK_BYTES)
    expect(performance.pendingBytes).toBe(BLOCK_BYTES)
    performance.complete(2000, BLOCK_BYTES, true)
    performance.begin(1_000_000, BLOCK_BYTES)
    performance.complete(1_001_000, BLOCK_BYTES, false)
    expect(performance.bytesPerSecond).toBe(BLOCK_BYTES)
    expect(completionCost(100, 'application-relay')).toBeLessThan(completionCost(200, 'direct'))
    expect(completionCost(100, 'direct')).toBeLessThan(completionCost(100, 'application-relay'))
    const unmeasured = new LanePerformance()
    unmeasured.superseded(BLOCK_BYTES, 100)
    expect(unmeasured.hasSuccessfulSample).toBe(false)
    const budget = new LaneRescues()
    expect(budget.acquire()).toBe(true)
    expect(budget.acquire()).toBe(true)
    expect(budget.acquire()).toBe(false)
    budget.release()
    expect(budget.acquire()).toBe(true)
  })

  it('rescues a frontier that received all payload bytes before stalling on completion', async () => {
    const observations: BlockSchedulingObservation[] = []
    const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
    let primarySignal!: AbortSignal
    let primaryObserver!: BlockReadObserver
    lanes.add({
      id: 1,
      fetchBlock: (_input, signal, observer) => {
        primarySignal = signal
        primaryObserver = observer!
        return new Promise((_resolve, reject) => {
          signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        })
      },
    }, 'application-relay')

    const read = lanes.fetch(demand(1n), routes, new AbortController().signal)
    await vi.advanceTimersByTimeAsync(10)
    // Exhaust payload budget and deliver trailing framing overhead without completing the RPC.
    primaryObserver.received(BLOCK_BYTES)
    primaryObserver.received(128)
    lanes.add(new BandwidthLane(2, 50), 'direct')
    await warm(lanes, 'direct', 50)

    // Still inside the initial cold-lane silence threshold (250ms): no premature hedge.
    await vi.advanceTimersByTimeAsync(150)
    expect(observations.some(value => value.localBlockIndex === 1n && value.purpose === 'rescue')).toBe(false)

    // Past the 250ms silence threshold: rescue recovers the stalled frontier on lane 2.
    await vi.advanceTimersByTimeAsync(150)
    await expect(read).resolves.toMatchObject({ localBlockIndex: 1n })
    expect(primarySignal.aborted).toBe(true)
    expect(observations).toContainEqual(expect.objectContaining({
      laneId: 2, localBlockIndex: 1n, purpose: 'rescue', rescueReason: 'no-progress',
    }))
    lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['remove', 'withdraw'] as const)(
    'rescues a %s-retired carrier after payload receipt without waiting for its stale forecast',
    async (retireMode) => {
      const observations: BlockSchedulingObservation[] = []
      const lanes = new LaneSet({ now: Date.now, onBlockScheduled: value => observations.push(value) })
      let calls = 0
      let closed = false
      let primarySignal!: AbortSignal
      let primaryObserver!: BlockReadObserver
      lanes.add({
        id: 1,
        fetchBlock: (input, signal, observer) => {
          calls += 1
          if (calls === 1) {
            return new Promise((resolve, reject) => {
              const abort = () => { clearTimeout(timer); reject(signal.reason) }
              const timer = setTimeout(() => {
                signal.removeEventListener('abort', abort)
                resolve(record(input))
              }, 5000)
              signal.addEventListener('abort', abort, { once: true })
            })
          }
          primarySignal = signal
          primaryObserver = observer!
          return new Promise((_resolve, reject) => {
            signal.addEventListener('abort', () => reject(signal.reason), { once: true })
          })
        },
        close: () => { closed = true },
      }, 'application-relay', 2)

      await warm(lanes, 'application-relay', 5000)
      const read = lanes.fetch(demand(1n), routes, new AbortController().signal)
      await vi.advanceTimersByTimeAsync(10)
      primaryObserver.received(BLOCK_BYTES)

      lanes.add(new BandwidthLane(2, 50), 'direct')
      await warm(lanes, 'direct', 50)
      if (retireMode === 'withdraw') lanes.withdraw(1, 2)
      else lanes.remove(1)
      expect(closed).toBe(false)

      // Surviving lane (50ms) rescues after its 2x hedge window, long before the retired 5000ms forecast.
      await vi.advanceTimersByTimeAsync(200)
      await expect(read).resolves.toMatchObject({ localBlockIndex: 1n })
      expect(primarySignal.aborted).toBe(true)
      expect(closed).toBe(retireMode === 'remove')
      if (retireMode === 'withdraw') {
        lanes.remove(1)
        expect(closed).toBe(true)
      }
      expect(observations).toContainEqual(expect.objectContaining({
        laneId: 2, localBlockIndex: 1n, purpose: 'rescue', rescueReason: 'no-progress',
      }))
      lanes.close()
      expect(vi.getTimerCount()).toBe(0)
    },
  )
})
