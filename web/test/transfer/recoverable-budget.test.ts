import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { REVISION_CODE_INVALID_LEASE, REVISION_CODE_LEASE_EXPIRED, REVISION_CODE_QUOTA } from '../../src/content/flow'
import { byteRange, type ByteRange } from '../../src/content/geometry'
import {
  RemoteOperationError,
  RevisionCapacityBusyError,
  RevisionLeaseExpiredError,
  type RevisionReader,
} from '../../src/content/session-services'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { createReceivedProtocolError } from '../../src/session/diagnostics'
import { createProtocolOperationIdentity, createProtocolSessionIdentity } from '../../src/session/identities'
import { TransferJob } from '../../src/transfer/job'
import { gate, id, makeShareFixture, outputFile } from './share-fixture'

const selection = new SelectionPolicy(true).snapshot()
const delay = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms))

function protocolCorrelation() {
  return Object.freeze({
    protocolSessionId: createProtocolSessionIdentity(id(30)),
    protocolOperationId: createProtocolOperationIdentity(31n),
  })
}

function capacityBusyError(retryAfterMilliseconds = 30_000): RevisionCapacityBusyError {
  return new RevisionCapacityBusyError(createReceivedProtocolError({
    requestKind: 'open_revisions',
    correlation: protocolCorrelation(),
    content: {
      scope: 'revision',
      code: REVISION_CODE_QUOTA,
      retryable: true,
      retryAfterMilliseconds,
    },
  }))
}

function leaseOperationError(code: number): RemoteOperationError {
  return new RemoteOperationError(createReceivedProtocolError({
    requestKind: 'request_blocks',
    correlation: protocolCorrelation(),
    content: {
      scope: 'revision',
      code,
      retryable: true,
    },
  }))
}

describe('TransferJob sender capacity', () => {
  it('parks refused lookaheads and retries only as many files as writers become available', async () => {
    vi.useFakeTimers()
    const first = gate(), second = gate(), rest = gate()
    try {
      const fixture = makeShareFixture([10, 11, 12, 13, 14, 15, 16].map(seed => ({
        seed, name: String(seed), bytes: new Uint8Array(seed < 13 ? 4 : 16),
      })))
      let live = 0, capacity = 5
      let refusals = 0
      const open: RevisionReader['open'] = async (fileId, signal) => {
        if (live >= capacity) {
          refusals += 1
          // Both probes are in flight before the first refusal closes lookahead.
          await delay(1)
          throw capacityBusyError(250)
        }
        live += 1
        const revision = await fixture.revisions.open(fileId, signal)
        return { ...revision, release: async () => { live -= 1; await revision.release() } }
      }
      const drained = vi.fn()
      const job = new TransferJob({
        ...fixture, selection, revisions: { open }, onPipelineDrained: drained,
        output: {
          sessionId: 'full', capabilities: { maxConcurrentFiles: 4, resumable: true, partialOutput: true },
          openFile: async request => {
            const write = [first, second][Number(request.path.at(-1)) - 10] ?? rest
            return outputFile({ writeAt: () => write.promise })
          },
        },
      })
      const run = job.run()
      // A different receiver takes one slot while the first probe is held.
      await vi.advanceTimersByTimeAsync(0)
      expect(live).toBe(5)
      capacity = 4
      first.resolve()
      await vi.advanceTimersByTimeAsync(65_000)
      expect(refusals).toBe(2)
      expect(live).toBe(4)
      expect(job.progress()).toMatchObject({ capacityWaitVisible: false, capacityWaitAttempts: 0 })
      expect(fixture.openedFileIds).toHaveLength(5)
      second.resolve()
      await vi.advanceTimersByTimeAsync(0)
      expect(fixture.openedFileIds).toHaveLength(6)
      expect(refusals).toBe(2)
      rest.resolve()
      await vi.advanceTimersByTimeAsync(0)
      expect(await run).toMatchObject({ status: 'completed', completedFiles: 7n })
      expect(live).toBe(0)
      expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({ capacityDeferrals: 2 }))
    } finally {
      first.resolve()
      second.resolve()
      rest.resolve()
      vi.useRealTimers()
    }
  })

  it.each([
    { capacity: 4, reclaim: 5 },
    { capacity: 4, reclaim: 6 },
    { capacity: 4, reclaim: 15 },
    { capacity: 4, reclaim: 16 },
    { capacity: 4, reclaim: 50 },
    { capacity: 4, reclaim: 'jitter' },
    { capacity: 5, reclaim: 6 },
    { capacity: 6, reclaim: 6 },
    { capacity: 8, reclaim: 6 },
    { capacity: 32, reclaim: 6 },
    { capacity: 4, reclaim: 5, restored: true },
    { capacity: 4, reclaim: 6, restored: true },
  ] as const)('adapts revision opens to sender capacity %o', async scenario => {
    vi.useFakeTimers({ now: 0 })
    try {
      const count = 80, writers = 4, retryAfter = 250
      const oneWayMs = 5, writeMs = 10, commitMs = 10
      const { capacity, reclaim } = scenario
      const restored = 'restored' in scenario
      const fixture = makeShareFixture(Array.from({ length: count }, (_, i) => ({
        seed: i + 10, name: String(i), bytes: new Uint8Array(4),
      })))
      const refusedAt = new Map<number, number>()
      const retryIntervals: number[] = []
      let live = 0, peak = 0, refused = 0
      const open: RevisionReader['open'] = async (fileId, signal) => {
        const previous = refusedAt.get(fileId[0]!)
        if (previous !== undefined) retryIntervals.push(Date.now() - previous)
        await delay(oneWayMs)
        const limit = restored && Date.now() >= retryAfter ? writers * 2 : capacity
        if (live >= limit) {
          refused += 1
          await delay(oneWayMs)
          refusedAt.set(fileId[0]!, Date.now())
          throw capacityBusyError(retryAfter)
        }
        live += 1
        peak = Math.max(peak, live)
        await delay(oneWayMs)
        const revision = await fixture.revisions.open(fileId, signal)
        return { ...revision, release: async () => {
          await revision.release()
          // The handoff resolves locally. Vary when the sender actually sees it
          // on either side of the next OPEN's five-millisecond outbound trip.
          const lag = reclaim === 'jitter' ? oneWayMs - 1 + fileId[0]! % 5 : reclaim
          setTimeout(() => { live -= 1 }, lag)
        } }
      }
      const job = new TransferJob({
        ...fixture, selection, revisions: { open },
        output: {
          sessionId: 'small-files', capabilities: { maxConcurrentFiles: writers, resumable: true, partialOutput: true },
          openFile: async () => outputFile({ writeAt: () => delay(writeMs), commit: () => delay(commitMs) }),
        },
      })
      const run = job.run().then(result => ({ result, elapsed: Date.now() }))
      await vi.runAllTimersAsync()
      const { result, elapsed } = await run
      expect(result).toMatchObject({ status: 'completed', completedFiles: BigInt(count) })
      expect(live).toBe(0)
      const batches = count / writers
      const openMs = 2 * oneWayMs, writeAndCommitMs = writeMs + commitMs
      expect(peak).toBe(restored ? 2 * writers : Math.min(capacity, 2 * writers))
      expect(retryIntervals).toHaveLength(refused)
      expect(retryIntervals.every(interval => interval >= retryAfter)).toBe(true)
      if (capacity >= 2 * writers) {
        expect(refused).toBe(0)
        expect(elapsed).toBeLessThanOrEqual(batches * writeAndCommitMs + 2 * openMs)
        return
      }
      expect(refused).toBeGreaterThan(0)
      if (typeof reclaim === 'number' && reclaim > commitMs + oneWayMs) {
        // Even a non-speculative replacement arrives before reclamation here.
        // Avoid paying a full retry interval for almost every batch.
        expect(refused).toBeLessThan(batches)
        expect(elapsed).toBeLessThan(batches * retryAfter)
        return
      }
      expect(refused).toBeLessThanOrEqual(writers)
      // Sleeping retries must not strand a writer while other files are ready.
      const batchMs = openMs + writeAndCommitMs
      expect(elapsed).toBeLessThanOrEqual((batches + 1) * batchMs)
    } finally {
      vi.useRealTimers()
    }
  })

  it('probes for a refused writer while long-running siblings still hold their leases', async () => {
    vi.useFakeTimers({ now: 0 })
    const writing = gate()
    try {
      const fixture = makeShareFixture([10, 11, 12, 13].map(seed => ({
        seed, name: String(seed), bytes: new Uint8Array(16),
      })))
      const retryAfter = 250
      const attempts: number[] = []
      const open: RevisionReader['open'] = async (fileId, signal) => {
        if (fileId[0] === 13) {
          attempts.push(Date.now())
          if (attempts.length === 1) throw capacityBusyError(retryAfter)
        }
        return fixture.revisions.open(fileId, signal)
      }
      const job = new TransferJob({
        ...fixture, selection, revisions: { open },
        output: {
          sessionId: 'busy-writer', capabilities: { maxConcurrentFiles: 4, resumable: true, partialOutput: true },
          openFile: async () => outputFile({ writeAt: () => writing.promise }),
        },
      })
      const run = job.run()
      await vi.advanceTimersByTimeAsync(retryAfter * 2)
      expect(attempts).toHaveLength(2)
      expect(attempts[1]).toBeGreaterThanOrEqual(retryAfter)
      expect(job.progress().capacityWaitingFiles).toBe(0)
      writing.resolve()
      expect(await run).toMatchObject({ status: 'completed', completedFiles: 4n })
    } finally {
      writing.resolve()
      vi.useRealTimers()
    }
  })

  it.each(['deferred', 'backoff'] as const)('cancels a refused lookahead during %s', async stage => {
    vi.useFakeTimers()
    const write = gate()
    try {
      const fixture = makeShareFixture([10, 11, 12].map(seed => ({
        seed, name: String(seed), bytes: new Uint8Array(4),
      })))
      const open = vi.fn<RevisionReader['open']>(async (fileId, signal) => {
        if (fileId[0] === 11) throw capacityBusyError()
        return fixture.revisions.open(fileId, signal)
      })
      const job = new TransferJob({
        ...fixture, selection, revisions: { open },
        output: {
          sessionId: 'capacity', capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
          openFile: async () => outputFile({ writeAt: () => write.promise }),
        },
      })
      const run = job.run()
      await vi.advanceTimersByTimeAsync(1_000)
      expect(job.progress().capacityWaitingFiles).toBe(0)
      if (stage === 'backoff') {
        write.resolve()
        await vi.advanceTimersByTimeAsync(0)
        expect(job.progress()).toMatchObject({
          capacityWaitingFiles: 1, capacityWaitVisible: true, capacityAccumulatedWaitMilliseconds: 0,
        })
        await vi.advanceTimersByTimeAsync(750)
      }
      expect(open).toHaveBeenCalledTimes(2)
      job.stop()
      write.resolve()
      expect(await run).toMatchObject(stage === 'backoff'
        ? { status: 'partial', partialReason: 'stopped', completedFiles: 1n, failedFiles: 0n }
        : { status: 'stopped', completedFiles: 0n, failedFiles: 0n })
      expect(job.progress().capacityWaitingFiles).toBe(0)
      expect(job.progress().capacityAccumulatedWaitMilliseconds).toBe(stage === 'backoff' ? 750 : 0)
      expect(vi.getTimerCount()).toBe(0)
      expect(open).toHaveBeenCalledTimes(2)
    } finally {
      write.resolve()
      vi.useRealTimers()
    }
  })

  it('pauses resumable transfers without file errors when sender capacity wait exhausts its budget', async () => {
    vi.useFakeTimers()
    try {
      const done = { seed: 61, name: 'done.bin', bytes: new Uint8Array([1, 2, 3, 4]) }
      const busy = { seed: 62, name: 'busy.bin', bytes: new Uint8Array([5, 6, 7, 8]) }
      const busyId = encodeBase64Url(id(busy.seed))
      const fixture = makeShareFixture([done, busy])
      let busyAttempts = 0

      const run = new TransferJob({
        ...fixture,
        selection,
        revisions: {
          open: async (fileId, signal) => {
            if (encodeBase64Url(fileId) === busyId) {
              busyAttempts += 1
              throw capacityBusyError(30_000)
            }
            return fixture.revisions.open(fileId, signal)
          },
        },
        output: {
          sessionId: 'sess-capacity-pause',
          capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
          openFile: async () => outputFile({}),
        },
      }).run()

      await vi.advanceTimersByTimeAsync(60_000)
      const result = await run

      expect(result.status).toBe('paused')
      expect(result.pauseReason).toBe('interrupted')
      expect(result.completedFiles).toBe(1n)
      expect(result.failedFiles).toBe(0n)
      expect(result.sourceRevisionFailures).toBeUndefined()
      expect(result.contentWarning).toBeUndefined()
      // At the exact deadline no time remains for another round trip.
      expect(busyAttempts).toBe(2)
    } finally {
      vi.useRealTimers()
    }
  })

  it('keeps non-resumable capacity wait exhaustion failed without misreporting source-unavailable', async () => {
    vi.useFakeTimers()
    try {
      const busy = { seed: 63, name: 'busy.bin', bytes: new Uint8Array([1, 2, 3, 4]) }
      const fixture = makeShareFixture([busy])

      const run = new TransferJob({
        ...fixture,
        selection,
        revisions: { open: async () => { throw capacityBusyError(30_000) } },
        output: {
          sessionId: 'sess-capacity-portable',
          capabilities: { maxConcurrentFiles: 1, resumable: false, partialOutput: false },
          openFile: async () => outputFile({}),
        },
      }).run()

      await vi.advanceTimersByTimeAsync(60_000)
      const result = await run

      expect(result.status).toBe('failed')
      expect(result.failedFiles).toBe(1n)
      expect(result.error).toBeInstanceOf(RevisionCapacityBusyError)
      expect(result.sourceRevisionFailures).toBeUndefined()
      expect(result.contentWarning?.missingFiles).toEqual([{ path: ['busy.bin'], reason: 'file-failed' }])
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('task-wide sender capacity stalls', () => {
  const capabilities = { maxConcurrentFiles: 4, resumable: true, partialOutput: true }
  const files = [10, 11, 12, 13].map(seed => ({ seed, name: String(seed), bytes: new Uint8Array(16) }))
  beforeEach(() => { vi.useFakeTimers({ now: 0 }) })
  afterEach(() => { vi.useRealTimers() })

  it('starts a full budget only after the last productive writer commits', async () => {
    const source = makeShareFixture(files)
    const transitions: number[] = []
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        if (id[0] === 13) throw capacityBusyError(250)
        return source.revisions.open(id, signal)
      } },
      onProgress: progress => {
        if (progress.capacityWaitVisible && transitions.length === 0) transitions.push(Date.now())
      },
      output: {
        sessionId: 'productive', capabilities,
        openFile: async () => outputFile({ writeAt: () => delay(15_000), commit: () => delay(10_000) }),
      },
    })
    const run = job.run()
    await vi.advanceTimersByTimeAsync(65_000)
    expect(job.progress()).toMatchObject({
      writtenBytes: 48n, completedFiles: 0, capacityWaitVisible: false, capacityAccumulatedWaitMilliseconds: 0,
    })
    await vi.advanceTimersByTimeAsync(64_999)
    expect(transitions).toEqual([70_000])
    expect(job.progress()).toMatchObject({
      completedFiles: 3, capacityWaitVisible: true, capacityWaitingFiles: 1, capacityAccumulatedWaitMilliseconds: 59_999,
    })
    await vi.advanceTimersByTimeAsync(1)
    expect(await run).toMatchObject({ status: 'paused', completedFiles: 3n, failedFiles: 0n })
    expect(vi.getTimerCount()).toBe(0)
  })

  it('shares one deadline and one backed-off probe across parallel refusals, including response latency', async () => {
    const lateProbes: number[] = []
    const open = vi.fn(async () => {
      if (Date.now() >= 59_000) lateProbes.push(Date.now())
      await delay(10)
      // A shorter cooldown on the last refusal must not start another round.
      throw capacityBusyError(lateProbes.length === 0 ? 250 : 100)
    })
    const drained = vi.fn()
    const visibility: boolean[] = []
    const job = new TransferJob({
      ...makeShareFixture(files), selection, revisions: { open }, onPipelineDrained: drained,
      onProgress: p => {
        if (visibility.at(-1) !== p.capacityWaitVisible) visibility.push(p.capacityWaitVisible)
      },
      output: { sessionId: 'saturated', capabilities, openFile: async () => outputFile({}) },
    })
    const run = job.run()
    await vi.advanceTimersByTimeAsync(265)
    expect(open).toHaveBeenCalledTimes(5)
    expect(job.progress()).toMatchObject({
      capacityWaitVisible: true, capacityWaitingFiles: 4, capacityWaitAttempts: 1, capacityAccumulatedWaitMilliseconds: 255,
    })
    await vi.advanceTimersByTimeAsync(60_009 - Date.now())
    expect(job.progress().capacityAccumulatedWaitMilliseconds).toBe(59_999)
    await vi.advanceTimersByTimeAsync(1)
    expect(await run).toMatchObject({ status: 'paused', pauseReason: 'interrupted', failedFiles: 0n })
    expect(visibility).toEqual([false, true, false])
    expect(open.mock.calls.length).toBeLessThan(40)
    expect(lateProbes).toHaveLength(1)
    expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({
      capacityAccumulatedWaitMilliseconds: 60_000, capacityTimeouts: 1, capacityWaitAttempts: open.mock.calls.length - 4,
    }))
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each([
    { mode: 'folder', latency: 10, output: capabilities, members: files },
    { mode: 'folder', latency: 400, output: capabilities, members: files },
    { mode: 'Portable', latency: 10, members: files.slice(0, 2),
      output: { maxConcurrentFiles: 1, resumable: false, partialOutput: false } },
  ])('detects late recovery in $mode with a $latency ms response', async ({ output, members, latency }) => {
    const source = makeShareFixture(members)
    const recoveredAt = 59_000
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        // Portable has already streamed a member that cannot be resumed on timeout.
        if (!output.resumable && id[0] === members[0]!.seed) return source.revisions.open(id, signal)
        const available = Date.now() >= recoveredAt
        await delay(latency)
        if (!available) throw capacityBusyError(250)
        return source.revisions.open(id, signal)
      } },
      output: { sessionId: 'late-recovery', capabilities: output, openFile: async () => outputFile({}) },
    })
    const run = job.run()
    const completedBefore = output.resumable ? 0 : 1
    await vi.advanceTimersByTimeAsync(recoveredAt)
    expect(job.progress()).toMatchObject({ capacityWaitVisible: true, completedFiles: completedBefore })
    // The first refusal starts the budget. Later files can incur separate waits.
    await vi.advanceTimersByTimeAsync(latency + 60_000 - recoveredAt)
    expect(job.progress().completedFiles).toBeGreaterThan(completedBefore)
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: BigInt(members.length) })
    expect(vi.getTimerCount()).toBe(0)
  })

  it('recovers ordinary writer concurrency on the first successful shared probe', async () => {
    const source = makeShareFixture(files)
    const recoveredAt = 4_000
    const writing = gate()
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        if (Date.now() < recoveredAt) throw capacityBusyError(250)
        return source.revisions.open(id, signal)
      } },
      output: { sessionId: 'recovery', capabilities, openFile: async () => outputFile({ writeAt: () => writing.promise }) },
    })
    const run = job.run()
    await vi.advanceTimersByTimeAsync(recoveredAt + 2_000)
    expect(source.readRanges).toHaveLength(4)
    expect(job.progress()).toMatchObject({ capacityWaitVisible: false, capacityWaitingFiles: 0 })
    writing.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 4n })
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['pause', 'stop'] as const)('honors %s during a shared probe and clears its deadline', async action => {
    let inFlight: AbortSignal | undefined
    const job = new TransferJob({
      ...makeShareFixture(files), selection,
      revisions: { open: async (_id, signal) => {
        if (!signal || Date.now() === 0) throw capacityBusyError(250)
        inFlight = signal
        return new Promise<never>((_, reject) => {
          signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        })
      } },
      output: { sessionId: 'cancel-probe', capabilities, openFile: async () => outputFile({}) },
    })
    const run = job.run()
    await vi.advanceTimersByTimeAsync(500)
    expect(inFlight?.aborted).toBe(false)
    job[action]()
    expect(await run).toMatchObject(action === 'pause'
      ? { status: 'paused', pauseReason: 'user', failedFiles: 0n }
      : { status: 'stopped', failedFiles: 0n })
    expect(inFlight?.aborted).toBe(true)
    expect(job.progress()).toMatchObject({ capacityWaitVisible: false, capacityAccumulatedWaitMilliseconds: 500 })
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each([false, true])('renews a spent budget on a newly written range only (write=%s)', async write => {
    const source = makeShareFixture(files.slice(0, 1))
    let attempts = 0
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        if (++attempts !== 2) throw capacityBusyError(30_000)
        return source.revisions.open(id, signal)
      } },
      broker: { readRange: async function* () {
        // A valid lease moves the bottleneck to the read, even if it eventually expires.
        await delay(65_000)
        if (write) yield { offset: 0n, data: new Uint8Array(4) }
        throw new RevisionLeaseExpiredError()
      } },
      output: { sessionId: 'reopen', capabilities, openFile: async () => outputFile({}) },
    })
    const run = job.run()
    await vi.advanceTimersByTimeAsync(94_999)
    expect(job.progress()).toMatchObject({ capacityWaitVisible: false, capacityAccumulatedWaitMilliseconds: 30_000 })
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'paused', failedFiles: 0n })
    expect(Date.now()).toBe(write ? 155_000 : 125_000)
    expect(job.progress().capacityAccumulatedWaitMilliseconds).toBe(write ? 90_000 : 60_000)
  })

  it('renews the budget after committing an empty file', async () => {
    const source = makeShareFixture(files.slice(0, 2).map(file => ({ ...file, bytes: new Uint8Array() })))
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        if (Date.now() === 0 || id[0] === 11) throw capacityBusyError(30_000)
        return source.revisions.open(id, signal)
      } },
      output: { sessionId: 'empty', capabilities, openFile: async () => outputFile({}) },
    })
    const run = job.run()
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'paused', completedFiles: 1n, completedBytes: 0n })
    expect(Date.now()).toBe(90_000)
  })

  it.each([999, 1_001])('settles Portable once when a probe crosses the deadline (response=%d ms)', async response => {
    const source = makeShareFixture(files.slice(0, 2))
    const release = vi.fn(async () => undefined)
    const job = new TransferJob({
      ...source, selection,
      revisions: { open: async (id, signal) => {
        if (id[0] === 10) return source.revisions.open(id, signal)
        if (Date.now() === 0) throw capacityBusyError(30_000)
        if (Date.now() < 59_000) throw capacityBusyError(29_000)
        // A late successful response still owns a lease, even after cancellation.
        await delay(response)
        return { ...await source.revisions.open(id), release }
      } },
      output: {
        sessionId: 'portable', capabilities: { maxConcurrentFiles: 1, resumable: false, partialOutput: false },
        openFile: async () => outputFile({}),
      },
    })
    const run = job.run()
    await vi.runAllTimersAsync()
    const result = await run
    expect(result).toMatchObject(response < 1_000
      ? { status: 'completed', completedFiles: 2n }
      : { status: 'failed', completedFiles: 1n, failedFiles: 1n, error: expect.any(RevisionCapacityBusyError) })
    expect(job.progress().capacityAccumulatedWaitMilliseconds).toBe(Math.min(59_000 + response, 60_000))
    expect(release).toHaveBeenCalledOnce()
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('TransferJob lease replacement budget', () => {
  it('resets lease replacement retries after durable progress so long transfers complete', async () => {
    const payload = new Uint8Array(20)
    for (let index = 0; index < payload.length; index += 1) payload[index] = index + 1
    const fixture = makeShareFixture([{ seed: 64, name: 'large.bin', bytes: payload }])
    const disk = new Uint8Array(payload.length)
    let savedRanges: readonly ByteRange[] = []
    let checkpoints = 0

    const result = await new TransferJob({
      ...fixture,
      selection,
      broker: {
        readRange: async function* (_desc, _lease, span) {
          const sliceEnd = span.start + 4n < span.end ? span.start + 4n : span.end
          yield { offset: span.start, data: payload.subarray(Number(span.start), Number(sliceEnd)) }
          if (sliceEnd < span.end) throw new RevisionLeaseExpiredError()
        },
      },
      output: {
        sessionId: 'sess-lease-progress',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => outputFile({
          completedRanges: savedRanges,
          writeAt: async (offset, data) => { disk.set(data, Number(offset)) },
          checkpoint: async ranges => {
            checkpoints += 1
            savedRanges = ranges
            return 'saved'
          },
        }),
      },
    }).run()

    expect(result.status).toBe('completed')
    expect(result.completedBytes).toBe(20n)
    expect(checkpoints).toBe(4)
    expect(fixture.openedFileIds).toHaveLength(5)
    expect([...disk]).toEqual([...payload])
  })

  it.each([
    ['RevisionLeaseExpiredError', () => new RevisionLeaseExpiredError(), 0n],
    ['RevisionLeaseExpiredError on resume', () => new RevisionLeaseExpiredError(), 4n],
    ['REVISION_CODE_LEASE_EXPIRED', () => leaseOperationError(REVISION_CODE_LEASE_EXPIRED), 0n],
    ['REVISION_CODE_INVALID_LEASE', () => leaseOperationError(REVISION_CODE_INVALID_LEASE), 0n],
  ] as const)('pauses after exhausting stalled lease retries for %s', async (_label, makeError, initialBytes) => {
    const payload = new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8])
    const fixture = makeShareFixture([{ seed: 65, name: 'clip.bin', bytes: payload }])
    let savedRanges: readonly ByteRange[] = initialBytes > 0n ? [byteRange(0n, initialBytes)] : []
    let stalledAttempts = 0

    const result = await new TransferJob({
      ...fixture,
      selection,
      broker: {
        readRange: async function* (_desc, _lease, span) {
          if (span.start === 0n) {
            yield { offset: span.start, data: payload.subarray(0, 4) }
          } else stalledAttempts += 1
          throw makeError()
        },
      },
      output: {
        sessionId: 'sess-lease-pause',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => outputFile({
          completedRanges: savedRanges,
          checkpoint: async ranges => {
            savedRanges = ranges
            return 'saved'
          },
        }),
      },
    }).run()

    expect(result.status).toBe('paused')
    expect(result.pauseReason).toBe('interrupted')
    expect(result.failedFiles).toBe(0n)
    expect(result.contentWarning).toBeUndefined()
    expect(stalledAttempts).toBe(4)
    expect(savedRanges).toEqual([byteRange(0n, 4n)])
  })

  it('keeps non-resumable lease replacement failures terminal without retrying', async () => {
    const fixture = makeShareFixture([{ seed: 66, name: 'portable.bin', bytes: new Uint8Array([1, 2, 3, 4]) }])
    const abort = vi.fn(async () => undefined)

    const result = await new TransferJob({
      ...fixture,
      selection,
      broker: {
        readRange: async function* () {
          yield await Promise.reject(new RevisionLeaseExpiredError())
        },
      },
      output: {
        sessionId: 'sess-lease-portable',
        capabilities: { maxConcurrentFiles: 1, resumable: false, partialOutput: false },
        openFile: async () => outputFile({ abort }),
      },
    }).run()

    expect(result.status).toBe('failed')
    expect(result.failedFiles).toBe(1n)
    expect(fixture.openedFileIds).toHaveLength(1)
    expect(abort).toHaveBeenCalledOnce()
  })
})
