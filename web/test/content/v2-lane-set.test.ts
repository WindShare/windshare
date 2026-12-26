import { afterEach, describe, expect, it, vi } from 'vitest'

import { BandwidthWaitError, capacityWaitFailure, MINIMUM_BANDWIDTH_RETRY_MILLISECONDS } from '../../src/contracts/capacity'
import { FileGeometry } from '../../src/content/geometry'
import {
  BlockDispatchSequenceAuthority,
  authenticatedBlockRoute,
  LaneSet,
  type BlockDemand,
  type BlockDispatchObservation,
  type BlockLane,
  type BlockReadObserver,
  type BlockRouteObservation,
} from '../../src/content/lane-set'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import type { BlockRouteEligibility } from '../../src/content/route-policy'
import { SessionRuntimeError } from '../../src/session/runtime-types'
import { OpaqueRelayFrameChannel } from '../../src/transport/relay/receiver/channel'
import { DEFAULT_RELAY_RECEIVE_CAPACITY } from '../../src/transport/relay/receiver/capacity'
import { deferred } from '../session/v2-send-fixture'
import { FakeSocket, relaySessionId } from '../transport/relay-receiver-fixture'

const ALL_ROUTES: BlockRouteEligibility = Object.freeze({
  active: true,
  allows: () => true,
  assertActive: () => undefined,
  subscribe: () => () => undefined,
})

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

const descriptor: FileRevisionDescriptor = Object.freeze({
  shareInstance: identity(1),
  shareInstanceId: 'share',
  fileId: identity(2),
  fileIdText: 'file',
  fileRevision: identity(3),
  fileRevisionText: 'revision',
  exactSize: 2n,
  geometry: new FileGeometry(2n, 1n),
})

function demand(index: bigint): BlockDemand {
  return { descriptor, leaseId: identity(4), localBlockIndex: index }
}

class DeferredLane implements BlockLane {
  readonly id: number
  readonly calls: bigint[] = []
  readonly #pending: Array<(record: BlockRecord) => void> = []

  constructor(id: number) {
    this.id = id
  }

  fetchBlock(input: BlockDemand): Promise<BlockRecord> {
    this.calls.push(input.localBlockIndex)
    return new Promise((resolve) => this.#pending.push(resolve))
  }

  resolve(index: number): void {
    const complete = this.#pending[index]
    if (complete === undefined) throw new Error('missing deferred lane call')
    complete({ descriptor, localBlockIndex: this.calls[index]!, data: Uint8Array.of(this.id) })
  }
}

class CancelThenLane implements BlockLane {
  readonly id: number
  calls = 0

  constructor(id: number) {
    this.id = id
  }

  fetchBlock(input: BlockDemand, signal: AbortSignal): Promise<BlockRecord> {
    this.calls += 1
    if (this.calls > 1) {
      return Promise.resolve({
        descriptor,
        localBlockIndex: input.localBlockIndex,
        data: Uint8Array.of(this.id),
      })
    }
    return new Promise((_resolve, reject) => {
      const abort = () => reject(signal.reason)
      signal.addEventListener('abort', abort, { once: true })
    })
  }
}

class ImmediateLane implements BlockLane {
  readonly id: number

  constructor(id: number) {
    this.id = id
  }

  fetchBlock(input: BlockDemand): Promise<BlockRecord> {
    return Promise.resolve({
      descriptor,
      localBlockIndex: input.localBlockIndex,
      data: Uint8Array.of(this.id),
    })
  }
}

function reportPressure(socket: FakeSocket, direction: 0 | 1, milliseconds: number): void {
  const notice = Uint8Array.of(0x57, 0x53, 0x32, 0x5a, 2, direction, 0, 0, ...relaySessionId, 0, 0, 0, 0)
  new DataView(notice.buffer).setUint32(16, milliseconds)
  socket.message(notice)
}

afterEach(() => vi.useRealTimers())

describe('v2 receiver LaneSet bandwidth admission', () => {
  it('waits for bandwidth honoring server hints and minimum floor without spending retries', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const lanes = new LaneSet()
    let calls = 0
    lanes.add({ id: 1, fetchBlock: async () => {
      calls++
      // First failure exercises the anti-spin floor; later failures verify server hints are not inflated to 30 s.
      const retryAfter = calls === 1 ? 500 : 15_000
      throw new BandwidthWaitError(retryAfter, new Error('fragment inactivity'))
    } }, 'application-relay')
    const result = lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)
    await vi.advanceTimersByTimeAsync(0)
    expect(calls).toBe(1)
    await vi.advanceTimersByTimeAsync(MINIMUM_BANDWIDTH_RETRY_MILLISECONDS - 1)
    expect(calls).toBe(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(calls).toBe(2)
    for (let round = 0; round < 17; round++) {
      const before = calls
      await vi.advanceTimersByTimeAsync(14_999)
      expect(calls).toBe(before)
      await vi.advanceTimersByTimeAsync(1)
      expect(calls).toBe(before + 1)
    }
    lanes.add(new ImmediateLane(2), 'direct')
    await expect(result).resolves.toMatchObject({ data: Uint8Array.of(2) })
    lanes.close()
  })

  it('admits one recovery block after both relay directions clear and resumes after authentication', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const socket = new FakeSocket(false)
    const channel = new OpaqueRelayFrameChannel(socket, relaySessionId, DEFAULT_RELAY_RECEIVE_CAPACITY)
    const scheduled = vi.fn()
    const lanes = new LaneSet({ onBlockScheduled: scheduled })
    const finishProbe = deferred<void>()
    const healthy = new ImmediateLane(1)
    let calls = 0
    lanes.add({
      id: healthy.id,
      async fetchBlock(input: BlockDemand, _signal: AbortSignal, observer?: BlockReadObserver) {
        calls++
        if (calls === 1) throw capacityWaitFailure(channel, new Error('fragment inactivity'))
        if (calls === 2) {
          observer?.received(1)
          await finishProbe.promise
        }
        return healthy.fetchBlock(input)
      },
    }, 'application-relay')
    reportPressure(socket, 0, 15_000)
    reportPressure(socket, 1, 15_000)
    const signal = new AbortController().signal
    const downloads = [lanes.fetch(demand(0n), ALL_ROUTES, signal), lanes.fetch(demand(1n), ALL_ROUTES, signal)]
    try {
      await vi.advanceTimersByTimeAsync(1_000)
      reportPressure(socket, 1, 0)
      await vi.advanceTimersByTimeAsync(1_000)
      expect(calls).toBe(1)
      reportPressure(socket, 0, 0)
      reportPressure(socket, 0, 15_000)
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(1)
      reportPressure(socket, 0, 0)
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(2)
      expect(scheduled).toHaveBeenLastCalledWith(expect.objectContaining({ purpose: 'capacity-recovery' }))

      reportPressure(socket, 0, 0)
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(2)
      finishProbe.resolve()
      await expect(Promise.all(downloads)).resolves.toHaveLength(2)
      expect(calls).toBe(3)
      expect(scheduled).toHaveBeenLastCalledWith(expect.objectContaining({ purpose: 'content' }))
    } finally {
      finishProbe.resolve()
      lanes.close()
      await Promise.allSettled(downloads)
      await channel.close()
    }
  })

  it('keeps work on a healthy direct lane while its receive credit is occupied', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const socket = new FakeSocket(false)
    const channel = new OpaqueRelayFrameChannel(socket, relaySessionId, DEFAULT_RELAY_RECEIVE_CAPACITY)
    const lanes = new LaneSet()
    const relayFetch = vi.fn(async () => { throw capacityWaitFailure(channel, new Error('fragment inactivity')) })
    const direct = new DeferredLane(2)
    lanes.add({ id: 1, fetchBlock: relayFetch }, 'application-relay')
    reportPressure(socket, 1, 15_000)
    const signal = new AbortController().signal
    const downloads = [lanes.fetch(demand(0n), ALL_ROUTES, signal), lanes.fetch(demand(1n), ALL_ROUTES, signal)]
    try {
      await vi.advanceTimersByTimeAsync(0)
      lanes.add(direct, 'direct')
      await vi.advanceTimersByTimeAsync(0)
      reportPressure(socket, 1, 0)
      await vi.advanceTimersByTimeAsync(0)
      expect(relayFetch).toHaveBeenCalledTimes(1)
      expect(direct.calls).toHaveLength(1)
      direct.resolve(0)
      await vi.advanceTimersByTimeAsync(0)
      expect([...direct.calls].sort()).toEqual([0n, 1n])
      direct.resolve(1)
      await Promise.all(downloads)
    } finally {
      lanes.close()
      for (const index of direct.calls.keys()) direct.resolve(index)
      await Promise.allSettled(downloads)
      await channel.close()
    }
  })

  it('uses clearance received before the wait registers and preserves backoff after a failed probe', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const socket = new FakeSocket(false)
    const channel = new OpaqueRelayFrameChannel(socket, relaySessionId, DEFAULT_RELAY_RECEIVE_CAPACITY)
    const lanes = new LaneSet()
    const healthy = new ImmediateLane(1)
    let calls = 0
    lanes.add({ id: healthy.id, fetchBlock: async input => {
      calls++
      if (calls <= 2) {
        reportPressure(socket, 1, 15_000)
        const failure = capacityWaitFailure(channel, new Error('fragment inactivity'))
        // Block cancellation can yield after classification but before the admission settles.
        if (calls === 1) reportPressure(socket, 1, 0)
        throw failure
      }
      return healthy.fetchBlock(input)
    } }, 'application-relay')
    const result = lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)
    try {
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(2)
      reportPressure(socket, 1, 0)
      await vi.advanceTimersByTimeAsync(14_999)
      expect(calls).toBe(2)
      await vi.advanceTimersByTimeAsync(1)
      await expect(result).resolves.toMatchObject({ data: Uint8Array.of(1) })
      expect(calls).toBe(3)
    } finally {
      lanes.close()
      await Promise.allSettled([result])
      await channel.close()
    }
  })

  it('cancels a bandwidth wait and releases its timer', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const lanes = new LaneSet()
    lanes.add({ id: 1, fetchBlock: async () => {
      throw new BandwidthWaitError(15_000, new Error('fragment inactivity'))
    } }, 'application-relay')
    const abort = new AbortController()
    const result = lanes.fetch(demand(0n), ALL_ROUTES, abort.signal)
    const rejection = expect(result).rejects.toThrow('user stopped')
    await vi.advanceTimersByTimeAsync(0)
    abort.abort(new Error('user stopped'))
    await rejection
    lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('v2 receiver LaneSet', () => {
  it('keeps a valid late block but does not attribute traffic to a retired route attestation', async () => {
    const observations: BlockRouteObservation[] = []
    const delivered: BlockRouteObservation[] = []
    const lanes = new LaneSet({
      onBlockFetched: fact => observations.push(fact),
      onBlockDelivered: fact => {
        delivered.push(fact)
        throw new Error('trace unavailable')
      },
    })
    const direct = new DeferredLane(1)
    lanes.add(direct, 'direct', 2)
    const result = lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)
    for (let turn = 0; turn < 16; turn++) await Promise.resolve()
    expect(lanes.samplingEvidence(1, 2)).toMatchObject({ offeredBytes: 1, settledBytes: 0 })
    lanes.remove(1)
    lanes.add(new ImmediateLane(1), 'application-relay', 3)
    direct.resolve(0)
    const retiredRecord = await result
    expect(retiredRecord.data).toEqual(Uint8Array.of(1))
    expect(authenticatedBlockRoute(retiredRecord)).toBeUndefined()
    expect(delivered).toMatchObject([{ laneId: 1, laneEpoch: 2, usefulBytes: 1 }])
    expect(observations).toEqual([])
    expect(lanes.samplingEvidence(1, 2)).toBeUndefined()
    expect(lanes.samplingEvidence(1, 3)).toMatchObject({ offeredBytes: 0, settledBytes: 0, completedBytes: 0 })
    const replacementRecord = await lanes.fetch(demand(1n), ALL_ROUTES, new AbortController().signal)
    expect(authenticatedBlockRoute(replacementRecord)).toBe('application-relay')
    expect(delivered[1]?.laneEpoch).toBe(3)
    expect(delivered[1]?.dispatchSequence).toBeGreaterThan(delivered[0]!.dispatchSequence)
    expect(observations).toMatchObject([{ route: 'application-relay', laneEpoch: 3, usefulBytes: 1 }])
    expect(lanes.samplingEvidence(1, 3)).toMatchObject({ offeredBytes: 1, settledBytes: 1, completedBytes: 1, completedAttempts: 1 })
    lanes.close()
  })

  it('distributes blocks and reports transport provenance only after each fetch succeeds', async () => {
    const observations: BlockRouteObservation[] = []
    const dispatches: BlockDispatchObservation[] = []
    const lanes = new LaneSet({
      onBlockDispatched: (observation) => dispatches.push(observation),
      onBlockFetched: (observation) => observations.push(observation),
    })
    const first = new DeferredLane(1)
    const second = new DeferredLane(2)
    lanes.add(first, 'direct', 0)
    lanes.add(second, 'application-relay', 9)
    const signal = new AbortController().signal

    const left = lanes.fetch(demand(0n), ALL_ROUTES, signal)
    const right = lanes.fetch(demand(1n), ALL_ROUTES, signal)
    for (let turn = 0; turn < 16; turn++) await Promise.resolve()
    expect(first.calls).toEqual([0n])
    expect(second.calls).toEqual([1n])
    expect(dispatches).toEqual([
      {
        dispatchSequence: 1,
        laneId: 1,
        laneEpoch: 0,
        route: 'direct',
        fileId: 'file',
        localBlockIndex: 0n,
      },
      {
        dispatchSequence: 2,
        laneId: 2,
        laneEpoch: 9,
        route: 'application-relay',
        fileId: 'file',
        localBlockIndex: 1n,
      },
    ])
    expect(observations).toEqual([])

    first.resolve(0)
    second.resolve(0)
    expect((await left).data).toEqual(Uint8Array.of(1))
    expect((await right).data).toEqual(Uint8Array.of(2))
    expect(observations).toEqual([
      {
        dispatchSequence: 1,
        laneId: 1,
        laneEpoch: 0,
        route: 'direct',
        fileId: 'file',
        localBlockIndex: 0n,
        usefulBytes: 1,
      },
      {
        dispatchSequence: 2,
        laneId: 2,
        laneEpoch: 9,
        route: 'application-relay',
        fileId: 'file',
        localBlockIndex: 1n,
        usefulBytes: 1,
      },
    ])
  })

  it('isolates dispatch observers and assigns sequence before lane invocation', async () => {
    const order: string[] = []
    const lane: BlockLane = {
      id: 7,
      fetchBlock: async (input) => {
        order.push('invoke')
        return { descriptor, localBlockIndex: input.localBlockIndex, data: Uint8Array.of(7) }
      },
    }
    const lanes = new LaneSet({
      onBlockDispatched: (observation) => {
        order.push(`dispatch-${observation.dispatchSequence}`)
        throw new Error('synthetic dispatch observer failure')
      },
      onBlockFetched: (observation) => order.push(`complete-${observation.dispatchSequence}`),
    })
    lanes.add(lane, 'direct', 11)

    await expect(lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal))
      .resolves.toMatchObject({ data: Uint8Array.of(7) })
    await expect(lanes.fetch(demand(1n), ALL_ROUTES, new AbortController().signal))
      .resolves.toMatchObject({ data: Uint8Array.of(7) })

    expect(order).toEqual([
      'dispatch-1', 'invoke', 'complete-1',
      'dispatch-2', 'invoke', 'complete-2',
    ])
  })

  it('keeps one dispatch sequence across protocol-generation lane-set replacement', async () => {
    const authority = new BlockDispatchSequenceAuthority()
    const sequences: number[] = []
    const observe = (observation: BlockDispatchObservation) => {
      sequences.push(observation.dispatchSequence)
    }
    const firstGeneration = new LaneSet({ dispatchSequence: authority, onBlockDispatched: observe })
    firstGeneration.add(new ImmediateLane(1), 'application-relay', 0)
    await firstGeneration.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)
    firstGeneration.close()

    const secondGeneration = new LaneSet({ dispatchSequence: authority, onBlockDispatched: observe })
    secondGeneration.add(new ImmediateLane(10), 'application-relay', 0)
    await secondGeneration.fetch(demand(1n), ALL_ROUTES, new AbortController().signal)

    expect(sequences).toEqual([1, 2])
    secondGeneration.close()
  })

  it('waits without polling until content policy admits a lane', async () => {
    const lanes = new LaneSet()
    const activation = lanes.waitForContentAdmission(ALL_ROUTES)
    expect(lanes.schedulingDemand().queuedBytes).toBe(0)
    const waiting = lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)
    await Promise.resolve()
    expect(lanes.schedulingDemand()).toMatchObject({ queuedBytes: 1, networkWaitingBytes: 0, capacityWaitingBytes: 0 })
    lanes.add(new ImmediateLane(7), 'application-relay')
    await activation
    await expect(waiting).resolves.toMatchObject({ data: Uint8Array.of(7) })
    lanes.close()
  })

  it('does not demote a healthy lane when the caller cancels its request', async () => {
    const lanes = new LaneSet()
    const first = new CancelThenLane(1)
    const second = new ImmediateLane(2)
    lanes.add(first, 'direct')
    lanes.add(second, 'direct')
    const controller = new AbortController()
    const cancelled = lanes.fetch(demand(0n), ALL_ROUTES, controller.signal)
    for (let turn = 0; turn < 16; turn++) await Promise.resolve()
    controller.abort(new DOMException('consumer left', 'AbortError'))
    await expect(cancelled).rejects.toMatchObject({ name: 'AbortError' })
    expect(lanes.samplingEvidence(1, 0)).toMatchObject({ offeredBytes: 1, settledBytes: 1, completedBytes: 0, cancelledAttempts: 1, failedAttempts: 0 })

    expect((await lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)).data).toEqual(Uint8Array.of(1))
    lanes.remove(2)
    expect((await lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)).data).toEqual(Uint8Array.of(1))
    expect(first.calls).toBe(3)
  })

  it('adopts a replacement lane that attaches while the failed attempt unwinds', async () => {
    const lanes = new LaneSet()
    const replacement = new ImmediateLane(2)
    lanes.add({
      id: 1,
      fetchBlock: async () => {
        lanes.remove(1)
        lanes.add(replacement, 'direct')
        throw new SessionRuntimeError('lane', 'detached')
      },
    }, 'application-relay')

    await expect(lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)).resolves.toMatchObject({
      data: Uint8Array.of(2),
    })
  })

  it('does not retry a content-domain failure across healthy physical lanes', async () => {
    const lanes = new LaneSet()
    const fallback = new DeferredLane(2)
    lanes.add({
      id: 1,
      fetchBlock: async () => { throw new Error('authenticated block failure') },
    }, 'direct')
    lanes.add(fallback, 'application-relay')

    await expect(lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)).rejects.toThrow(
      'authenticated block failure',
    )
    expect(fallback.calls).toEqual([])
  })
})

describe('v2 receiver LaneSet delivery confirmation', () => {
  it('tracks authenticated block delivery per exact live lane generation', async () => {
    const lanes = new LaneSet()
    lanes.add(new ImmediateLane(7), 'turn', 2)
    expect(lanes.hasDelivered(7, 2)).toBe(false)

    await expect(lanes.fetch(demand(0n), ALL_ROUTES, new AbortController().signal)).resolves.toMatchObject({
      data: Uint8Array.of(7),
    })
    expect(lanes.hasDelivered(7, 2)).toBe(true)
    expect(lanes.hasDelivered(7, 1)).toBe(false)
    expect(lanes.hasDelivered(8, 2)).toBe(false)

    lanes.withdraw(7, 2)
    expect(lanes.hasDelivered(7, 2)).toBe(false)
    lanes.remove(7)
    expect(lanes.hasDelivered(7, 2)).toBe(false)
    lanes.close()
  })
})

describe('v2 receiver LaneSet bandwidth wait observation', () => {
  it('reports bandwidth waiting only when all eligible lanes are backed off while content is queued', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] })
    const lanes = new LaneSet()
    const transitions: boolean[] = []
    const unsubscribe = lanes.subscribeBandwidthWait(ALL_ROUTES, waiting => transitions.push(waiting))
    expect(transitions).toEqual([false])

    lanes.add({ id: 1, fetchBlock: async () => {
      throw new BandwidthWaitError(15_000, new Error('fragment inactivity'))
    } }, 'application-relay')

    const abort = new AbortController()
    const pending = lanes.fetch(demand(0n), ALL_ROUTES, abort.signal)
    await vi.advanceTimersByTimeAsync(0)
    expect(transitions).toEqual([false, true])

    // Adding a ready direct lane unblocks the download immediately.
    lanes.add(new ImmediateLane(2), 'direct')
    await expect(pending).resolves.toMatchObject({ data: Uint8Array.of(2) })
    expect(transitions).toEqual([false, true, false])

    // With direct still ready, a subsequent relay bandwidth wait must not report waiting.
    const second = lanes.fetch(demand(1n), ALL_ROUTES, abort.signal)
    await expect(second).resolves.toMatchObject({ data: Uint8Array.of(2) })
    expect(transitions).toEqual([false, true, false])

    // Removing the direct lane and queuing again re-enters waiting, then clears on cancel.
    lanes.remove(2)
    const cancel = new AbortController()
    const third = lanes.fetch(demand(0n), ALL_ROUTES, cancel.signal)
    const rejected = expect(third).rejects.toThrow('stopped')
    await vi.advanceTimersByTimeAsync(0)
    expect(transitions).toEqual([false, true, false, true])

    cancel.abort(new Error('stopped'))
    await rejected
    expect(transitions).toEqual([false, true, false, true, false])

    unsubscribe()
    lanes.close()
    expect(vi.getTimerCount()).toBe(0)
  })
})
