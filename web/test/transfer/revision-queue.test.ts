import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { REVISION_CODE_BUSY, REVISION_CODE_QUOTA } from '../../src/content/flow'
import { RemoteRevisionError, RevisionCapacityBusyError } from '../../src/content/session-services'
import { createReceivedProtocolError } from '../../src/session/diagnostics'
import { createProtocolOperationIdentity, createProtocolSessionIdentity } from '../../src/session/identities'
import { TransferJob } from '../../src/transfer/job'
import { RevisionQueue } from '../../src/transfer/revision-queue'
import { id, makeShareFixture, outputFile } from './share-fixture'

const RETRY_AFTER_MS = 250
const FIRST_FILE_SEED = 10
const delay = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms))

function refusal(kind: 'capacity' | 'busy', retryAfterMilliseconds = RETRY_AFTER_MS) {
  const failure = createReceivedProtocolError({
    requestKind: 'open_revisions',
    correlation: {
      protocolSessionId: createProtocolSessionIdentity(id(40)),
      protocolOperationId: createProtocolOperationIdentity(41n),
    },
    content: kind === 'capacity'
      ? { scope: 'revision', code: REVISION_CODE_QUOTA, retryable: true, retryAfterMilliseconds }
      : { scope: 'revision', code: REVISION_CODE_BUSY, retryable: false },
  })
  return kind === 'capacity' ? new RevisionCapacityBusyError(failure) : new RemoteRevisionError(failure)
}

// The fourth commit outlasts three streaming successors. Admitting those streams
// first leaves no writer for the refused small file until a stream finishes.
function mixedJob(checkFifth: (attempt: number) => Promise<void>, commits = [400, 500, 600, 60_000]) {
  const fixture = makeShareFixture(Array.from({ length: 8 }, (_, index) => ({
    seed: index + FIRST_FILE_SEED, name: String(index + 1), bytes: new Uint8Array(index < 5 ? 4 : 16),
  })))
  const attempts: number[] = [], opens: number[] = [], writes: number[] = []
  const job = new TransferJob({
    ...fixture, selection: new SelectionPolicy(true).snapshot(),
    revisions: {
      open: async (fileId, signal) => {
        const file = fileId[0]! - FIRST_FILE_SEED + 1
        opens.push(file)
        if (file === 5) {
          attempts.push(Date.now())
          await checkFifth(attempts.length)
        }
        if (file >= 5) await delay(10)
        return fixture.revisions.open(fileId, signal)
      },
    },
    output: {
      sessionId: 'mixed-files', capabilities: { maxConcurrentFiles: 4, resumable: true, partialOutput: true },
      openFile: async request => {
        const file = Number(request.path.at(-1))
        writes.push(file)
        return outputFile({
          writeAt: async offset => { if (file > 5 && offset === 0n) await delay(10_000) },
          commit: () => delay(commits[file - 1] ?? 1),
        })
      },
    },
  })
  return { run: job.run(), attempts, opens, writes }
}

describe('revision admission under contention', () => {
  beforeEach(() => { vi.useFakeTimers({ now: 0 }) })
  afterEach(() => { vi.useRealTimers() })

  it('treats a fifth open as speculative while four files are publishing', async () => {
    const source = makeShareFixture(Array.from({ length: 5 }, (_, i) => ({
      seed: FIRST_FILE_SEED + i, name: String(i), bytes: new Uint8Array(4),
    })))
    const attempts: number[] = []
    const drained = vi.fn()
    const commitMs = 2 * RETRY_AFTER_MS
    const job = new TransferJob({
      ...source, selection: new SelectionPolicy(true).snapshot(), onPipelineDrained: drained,
      revisions: { open: async (id, signal) => {
        if (id[0] === FIRST_FILE_SEED + 4) {
          attempts.push(Date.now())
          if (attempts.length === 1) throw refusal('capacity')
        }
        return source.revisions.open(id, signal)
      } },
      output: {
        sessionId: 'publishing', capabilities: { maxConcurrentFiles: 6, resumable: true, partialOutput: true },
        openFile: async () => outputFile({ commit: () => delay(commitMs) }),
      },
    })
    const run = job.run()
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 5n })
    expect(attempts).toEqual([0, commitMs])
    expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({
      capacityDeferrals: 1, demandRefusals: 0, capacityAccumulatedWaitMilliseconds: 0,
    }))
  })

  it.each(['busy', 'capacity'] as const)('gives a ready %s retry the next demand before unsent streams', async kind => {
    const { run, attempts, opens, writes } = mixedJob(async attempt => {
      if (attempt === 1) {
        await delay(10)
        throw refusal(kind)
      }
    })
    await vi.advanceTimersByTimeAsync(600)
    expect(writes).toContain(5)
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 8n })
    expect(attempts).toEqual([0, 400])
    expect(opens.indexOf(6)).toBeGreaterThan(opens.lastIndexOf(5))
  })

  it('keeps writers moving when a later preparation finishes before the promoted check', async () => {
    const { run, attempts, writes } = mixedJob(async attempt => {
      if (attempt === 1) {
        await delay(10)
        throw refusal('busy')
      }
      await delay(50)
    })
    await vi.advanceTimersByTimeAsync(420)
    expect(attempts).toEqual([0, 400])
    expect(writes.slice(4)).toEqual([6])
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'completed' })
  })

  it('allows healthy files through before Retry-After and prioritizes the retry once due', async () => {
    const { run, attempts, writes } = mixedJob(async attempt => {
      if (attempt === 1) {
        await delay(10)
        throw refusal('capacity')
      }
    }, [100, 400, 500, 60_000])
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject({ status: 'completed' })
    expect(attempts).toEqual([0, 400])
    expect(writes.slice(4, 6)).toEqual([6, 5])
  })

  it('retries a refused writer when its deadline coincides with a window probe', async () => {
    const fixture = makeShareFixture(Array.from({ length: 5 }, (_, index) => ({
      seed: index + 10, name: String(index), bytes: new Uint8Array(16),
    })))
    const opens: number[] = []
    const queue = new RevisionQueue({
      demandLimit: 4, maxDepth: 4,
      signal: new AbortController().signal,
      reader: { open: async (fileId, signal) => {
        opens.push(fileId[0]!)
        if (opens.length === 4) throw refusal('capacity')
        return fixture.revisions.open(fileId, signal)
      } },
    })
    const pending = [10, 11, 12, 13, 14].map(seed => queue.open(id(seed)))
    await vi.advanceTimersByTimeAsync(RETRY_AFTER_MS)
    expect(opens.slice(3, 5)).toEqual([13, 13])
    for (const item of pending) {
      const reservation = await item
      reservation.releaseDemand()
      await reservation.retire()
    }
  })

  it('ends an incomplete retry interval at the wait budget without leaving timers or opening early', async () => {
    const open = vi.fn(async () => { throw refusal('capacity', 23_000) })
    const queue = new RevisionQueue({ demandLimit: 1, maxDepth: 1, reader: { open }, signal: new AbortController().signal })
    const result = expect(queue.open(id(10))).rejects.toBeInstanceOf(RevisionCapacityBusyError)
    await vi.advanceTimersByTimeAsync(60_000)
    await result
    expect(open).toHaveBeenCalledTimes(3)
    expect(queue.capacity.progress).toEqual({
      capacityWaitingFiles: 0, capacityWaitVisible: false, capacityWaitAttempts: 2,
      capacityAccumulatedWaitMilliseconds: 60_000,
    })
    expect(vi.getTimerCount()).toBe(0)
  })

  it('retires a late lease if the response runs before the overdue timeout callback', async () => {
    const fixture = makeShareFixture([{ seed: 10, name: 'late', bytes: new Uint8Array(4) }])
    const release = vi.fn(async () => undefined)
    const clock = vi.spyOn(performance, 'now')
    try {
      const queue = new RevisionQueue({
        demandLimit: 1, maxDepth: 1,
        signal: new AbortController().signal,
        reader: { open: async fileId => {
          if (Date.now() === 0) throw refusal('capacity')
          clock.mockReturnValue(60_001)
          return { ...await fixture.revisions.open(fileId), release }
        } },
      })
      const outcome = expect(queue.open(id(10))).rejects.toBeInstanceOf(RevisionCapacityBusyError)
      await vi.advanceTimersByTimeAsync(RETRY_AFTER_MS)
      await outcome
      expect(queue.stats.capacityTimeouts).toBe(1)
      expect(queue.capacity.progress.capacityAccumulatedWaitMilliseconds).toBe(60_000)
      expect(release).toHaveBeenCalledOnce()
      expect(vi.getTimerCount()).toBe(0)
    } finally {
      clock.mockRestore()
    }
  })

  it.each([900, Infinity])('yields after an early busy check and bounds final confirmation (locked until %s)', async until => {
    const { run, attempts, writes } = mixedJob(async () => {
      if (Date.now() >= until) return
      await delay(315)
      throw refusal('busy')
    })
    await vi.runAllTimersAsync()
    expect(await run).toMatchObject(until === Infinity
      ? { status: 'partial', completedFiles: 7n, failedFiles: 1n }
      : { status: 'completed', completedFiles: 8n })
    expect(attempts).toHaveLength(3)
    expect(attempts[1]).toBe(400)
    expect(attempts[2]).toBeGreaterThanOrEqual(10_000)
    expect(writes.slice(4, 7)).toEqual([6, 7, 8])
  })
})
