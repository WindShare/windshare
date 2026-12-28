import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { FRAGMENT_PAYLOAD_BYTES } from '../../src/content/flow'
import { FileGeometry, type ByteRange } from '../../src/content/geometry'
import { MAXIMUM_BLOCK_RECORD_OVERHEAD_BYTES } from '../../src/content/records'
import { RevisionLeaseExpiredError, type RevisionReader } from '../../src/content/session-services'
import { RetryableFilePublishError } from '../../src/transfer/fault'
import { TransferJob } from '../../src/transfer/job'
import type { TransferOutputSession } from '../../src/transfer/output-port'
import { gate, makeShareFixture, outputFile } from './share-fixture'

const FIRST_FILE_SEED = 10
const selection = new SelectionPolicy(true).snapshot()
const flush = () => vi.advanceTimersByTimeAsync(0)

function fixture(count: number, size = 4) {
  const share = makeShareFixture(Array.from({ length: count }, (_, i) => ({
    seed: FIRST_FILE_SEED + i, name: String(i), bytes: new Uint8Array(size),
  })))
  const releases: number[] = []
  const revisions: RevisionReader = {
    open: async (fileId, signal) => {
      const opened = await share.revisions.open(fileId, signal)
      const index = releases.push(0) - 1
      return { ...opened, release: async () => { releases[index] = releases[index]! + 1 } }
    },
  }
  return { ...share, revisions, releases, selection }
}

function destination(maxConcurrentFiles: number, openFile: TransferOutputSession['openFile']): TransferOutputSession {
  return {
    sessionId: 'output', openFile,
    capabilities: { maxConcurrentFiles, partialOutput: true, resumable: true },
  }
}

describe('file pipeline', () => {
  beforeEach(() => { vi.useFakeTimers() })
  afterEach(() => { vi.useRealTimers() })

  it('overlaps local publication only after the last write and drains every lease on pause', async () => {
    const share = fixture(14)
    const write = gate(), commit = gate()
    const openFile = vi.fn(async () => outputFile({ writeAt: () => write.promise, commit: () => commit.promise }))
    const drained = vi.fn()
    const job = new TransferJob({ ...share, output: destination(6, openFile), onPipelineDrained: drained })
    const run = job.run()
    await flush()
    expect(share.readRanges).toHaveLength(4)
    expect(openFile).toHaveBeenCalledTimes(4)
    expect(share.releases).toEqual(Array(8).fill(0))

    write.resolve()
    await flush()
    expect(share.readRanges).toHaveLength(6)
    expect(share.releases).toEqual([1, 1, 1, 1, 1, 1, 0, 0, 0, 0])
    expect(job.progress()).toMatchObject({ completedFiles: 0, materializedBytes: 24n })
    job.pause()
    await flush()
    expect(share.releases).toEqual(Array(10).fill(1))
    expect(drained).not.toHaveBeenCalled()
    commit.resolve()
    expect(await run).toMatchObject({ status: 'paused', completedFiles: 6n, failedFiles: 0n })
    expect(openFile).toHaveBeenCalledTimes(6)
    expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({
      fileLimit: 10, revisionWindow: 4, readerLimit: 4, peakReaders: 4, writerLimit: 6, peakWriters: 6,
    }))
  })

  const maxPayload = FRAGMENT_PAYLOAD_BYTES - MAXIMUM_BLOCK_RECORD_OVERHEAD_BYTES
  it.each([
    { kind: 'multiple blocks', bytes: 16, chunk: 8 },
    { kind: 'one fragmented block', bytes: maxPayload + 1, chunk: FRAGMENT_PAYLOAD_BYTES },
  ])('keeps a waiting stream ahead of small files ($kind)', async ({ bytes, chunk }) => {
    const files = [4, 4, 4, 4, bytes, maxPayload]
    const share = makeShareFixture(files.map((size, i) => ({
      seed: FIRST_FILE_SEED + i, name: String(i), bytes: new Uint8Array(size),
    })))
    const first = gate(), rest = gate()
    const order: string[] = []
    const job = new TransferJob({
      ...share, selection,
      revisions: { open: async (id, signal) => {
        const opened = await share.revisions.open(id, signal)
        const { descriptor } = opened
        const chunkSize = id[0] === FIRST_FILE_SEED + 4 ? chunk : FRAGMENT_PAYLOAD_BYTES
        const geometry = new FileGeometry(descriptor.exactSize, BigInt(chunkSize))
        return { ...opened, descriptor: { ...descriptor, geometry } }
      } },
      broker: { readRange: async function* (desc) {
        yield { offset: 0n, data: new Uint8Array(Number(desc.exactSize)) }
      } },
      output: destination(6, async request => {
        const name = request.path.at(-1)!
        order.push(name)
        return outputFile({ commit: () => name === '0' ? first.promise : rest.promise })
      }),
    })
    const run = job.run()
    await flush()
    expect(share.openedFileIds).toHaveLength(6)
    expect(order).toEqual(['0', '1', '2', '3'])
    first.resolve()
    await flush()
    expect(order).toEqual(['0', '1', '2', '3', '4', '5'])
    rest.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 6n })
  })

  it('recovers all read slots after lease loss and returns only the writer on publication retry', async () => {
    const share = fixture(12)
    const retryReads = gate()
    let expired = 0, waiting = 0, discarded = false
    const job = new TransferJob({
      ...share,
      broker: { readRange: async function* (...args) {
        if (expired < 4) {
          expired += 1
          throw new RevisionLeaseExpiredError()
        }
        if (discarded) {
          waiting += 1
          await retryReads.promise
        }
        yield* share.broker.readRange(...args)
      } },
      output: destination(6, async () => outputFile({ commit: async () => {
        if (discarded) return
        discarded = true
        throw new RetryableFilePublishError(new Error('discarded'))
      } })),
    })
    const run = job.run()
    await flush()
    expect(waiting).toBe(4)
    retryReads.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 12n, completedBytes: 48n })
    expect(share.releases).toEqual(Array(12 + 4 + 1).fill(1))
  })

  it('bounds prepared leases and does not fetch or touch the next destination before commit', async () => {
    const share = fixture(17)
    const opening = gate(), write = gate(), commit = gate()
    const open = vi.fn<RevisionReader['open']>(async (...args) => {
      await opening.promise
      return share.revisions.open(...args)
    })
    const openFile = vi.fn(async () => outputFile({
      writeAt: () => write.promise, commit: () => commit.promise,
    }))
    const drained = vi.fn()
    const job = new TransferJob({
      ...share, revisions: { open }, output: destination(4, openFile), onPipelineDrained: drained,
    })
    const run = job.run()
    await flush()
    expect(open).toHaveBeenCalledTimes(4)
    opening.resolve()
    await flush()
    expect(share.openedFileIds).toHaveLength(8)
    expect(share.readRanges).toHaveLength(4)
    expect(openFile).toHaveBeenCalledTimes(4)
    expect(share.releases).toEqual(Array(8).fill(0))

    write.resolve()
    await flush()
    expect(share.releases).toEqual([1, 1, 1, 1, 0, 0, 0, 0])
    expect(openFile).toHaveBeenCalledTimes(4)
    expect(job.progress()).toMatchObject({ completedFiles: 0, materializedBytes: 16n })
    expect(drained).not.toHaveBeenCalled()
    commit.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 17n, completedBytes: 68n })
    expect(share.releases).toEqual(Array(17).fill(1))
    expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({
      revisionWindow: 4, peakOpening: 4, peakWriters: 4,
    }))
    expect(drained.mock.calls[0]![1].admissionWaits).toBeGreaterThan(0)
  })

  it('keeps the revision window behind multi-block reads but overlaps publication', async () => {
    const share = fixture(3, 16)
    const write = gate(), commit = gate()
    const openFile = vi.fn(async () => outputFile({
      writeAt: () => write.promise, commit: () => commit.promise,
    }))
    const job = new TransferJob({ ...share, output: destination(1, openFile) })
    const run = job.run()
    await flush()
    expect(share.openedFileIds).toHaveLength(1)
    write.resolve()
    await flush()
    expect(share.releases).toEqual([1, 0])
    expect(openFile).toHaveBeenCalledOnce()
    commit.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedBytes: 48n })
    expect(share.releases).toEqual([1, 1, 1])
  })

  it('reuses a settled writer while the job still owns a pending lease retirement', async () => {
    const share = fixture(2)
    const retiring = gate()
    const commit = vi.fn(async () => undefined)
    const drained = vi.fn()
    const job = new TransferJob({
      ...share, onPipelineDrained: drained,
      revisions: { open: async (...args) => {
        const opened = await share.revisions.open(...args)
        if (share.openedFileIds.length !== 1) return opened
        return { ...opened, release: async () => { await retiring.promise; await opened.release() } }
      } },
      output: destination(1, async () => outputFile({ commit })),
    })
    const run = job.run()
    await flush()
    expect(commit).toHaveBeenCalledTimes(2)
    expect(share.releases).toEqual([0, 1])
    expect(drained).not.toHaveBeenCalled()
    retiring.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 2n })
    expect(share.releases).toEqual([1, 1])
    expect(drained).toHaveBeenCalledOnce()
  })

  it.each(['pause', 'stop', 'detach'] as const)('retires prepared leases on %s while the writer is blocked', async exit => {
    const share = fixture(5)
    const write = gate()
    const openFile = vi.fn(async () => outputFile({ writeAt: () => write.promise }))
    const job = new TransferJob({ ...share, output: destination(1, openFile) })
    const run = job.run()
    await flush()
    expect(share.releases).toEqual([0, 0])
    job[exit]()
    await flush()
    expect(share.releases).toEqual([0, 1])
    write.resolve()
    const status = { pause: 'paused', stop: 'stopped', detach: 'detached' }[exit]
    expect(await run).toMatchObject({ status, failedFiles: 0n })
    expect(openFile).toHaveBeenCalledOnce()
    expect(share.releases).toEqual([1, 1])
  })

  it('continues on each durable advance but yields on a subsequent stall', async () => {
    const share = fixture(2, 16)
    let saved: readonly ByteRange[] = []
    const order: string[] = []
    const drained = vi.fn()
    const starts: bigint[] = []
    const job = new TransferJob({
      ...share, onPipelineDrained: drained,
      broker: {
        readRange: async function* (desc, lease, span, options) {
          starts.push(span.start)
          const firstFile = desc.fileId[0] === FIRST_FILE_SEED
          if (firstFile && starts.length === 3) throw new RevisionLeaseExpiredError()
          for await (const chunk of share.broker.readRange(desc, lease, span, options)) {
            yield chunk
            if (firstFile && starts.length <= 2) throw new RevisionLeaseExpiredError()
          }
        },
      },
      output: destination(1, async request => {
        const name = request.path.at(-1)!
        order.push(name)
        return outputFile({
          completedRanges: name === '0' ? saved : [],
          checkpoint: async ranges => { saved = ranges; return 'saved' },
        })
      }),
    })
    expect(await job.run()).toMatchObject({ status: 'completed', completedFiles: 2n, completedBytes: 32n })
    expect(order).toEqual(['0', '0', '0', '1', '0'])
    expect(starts).toEqual([0n, 4n, 8n, 0n, 8n])
    expect(share.releases).toEqual([1, 1, 1, 1, 1])
    expect(drained).toHaveBeenCalledWith(job.transferJobId, expect.objectContaining({ checkpointContinuations: 2 }))
  })

  it('finishes an interrupted initial resume while the other writers are still busy', async () => {
    const share = fixture(5, 50)
    const interrupt = gate(), siblings = gate()
    const starts: bigint[] = []
    const job = new TransferJob({
      ...share,
      broker: {
        readRange: async function* (desc, lease, span, options) {
          if (desc.fileId[0] === FIRST_FILE_SEED) {
            starts.push(span.start)
            if (starts.length === 1) {
              await interrupt.promise
              throw new RevisionLeaseExpiredError()
            }
          } else await siblings.promise
          yield* share.broker.readRange(desc, lease, span, options)
        },
      },
      output: destination(4, async request => outputFile(request.path.at(-1) === '0'
        ? { savedRevision: request.revision, completedRanges: [{ start: 0n, end: 49n }] }
        : {})),
    })
    const run = job.run()
    await flush()
    expect(share.openedFileIds).toHaveLength(4)
    interrupt.resolve()
    await flush()
    expect(starts).toEqual([49n, 49n])
    expect(job.progress()).toMatchObject({ completedFiles: 1, materializedBytes: 50n })
    siblings.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedBytes: 250n })
    expect(share.releases).toEqual([1, 1, 1, 1, 1, 1])
  })

  it.each([
    { savedBytes: 0n, stalls: 1, expected: ['0', '1', '0'] },
    { savedBytes: 8n, stalls: 2, expected: ['0', '0', '1', '0'] },
  ])('yields on stall #$stalls with $savedBytes bytes saved', async ({ savedBytes, stalls, expected }) => {
    const share = fixture(2, 16)
    const order: string[] = []
    const saved = savedBytes > 0n ? [{ start: 0n, end: savedBytes }] : []
    let attempts = 0
    const job = new TransferJob({
      ...share,
      broker: {
        readRange: async function* (desc, lease, span, options) {
          if (desc.fileId[0] === FIRST_FILE_SEED && ++attempts <= stalls) throw new RevisionLeaseExpiredError()
          yield* share.broker.readRange(desc, lease, span, options)
        },
      },
      output: destination(1, async request => {
        const name = request.path.at(-1)!
        order.push(name)
        return outputFile({ completedRanges: name === '0' ? saved : [] })
      }),
    })
    expect(await job.run()).toMatchObject({ status: 'completed', completedBytes: 32n })
    expect(order).toEqual(expected)
    expect(share.readRanges.map(range => range.start)).toEqual([0n, savedBytes])
    expect(job.progress().materializedBytes).toBe(32n)
  })

  it('returns both slots before retrying a discarded publication with a prepared sibling', async () => {
    const share = fixture(2)
    const commit = gate()
    const order: string[] = []
    const output = destination(1, async request => {
      order.push(request.path.at(-1)!)
      if (order.length > 1) return outputFile({})
      return outputFile({ commit: async () => {
        await commit.promise
        throw new RetryableFilePublishError(new Error('discarded'))
      } })
    })
    const run = new TransferJob({ ...share, output }).run()
    await flush()
    expect(share.releases).toEqual([1, 0])
    commit.resolve()
    expect(await run).toMatchObject({ status: 'completed', completedFiles: 2n, completedBytes: 8n })
    expect(order).toEqual(['0', '1', '0'])
    expect(share.releases).toEqual([1, 1, 1])
  })

  it('does not speculate past an all-or-nothing writer that fails at commit', async () => {
    const share = fixture(3)
    const commit = gate()
    const cause = new Error('publication failed')
    const output: TransferOutputSession = {
      sessionId: 'portable',
      capabilities: { maxConcurrentFiles: 1, partialOutput: false, resumable: false },
      openFile: async () => outputFile({ commit: async () => { await commit.promise; throw cause } }),
    }
    const run = new TransferJob({ ...share, output }).run()
    await flush()
    expect(share.releases).toEqual([1])
    commit.resolve()
    expect(await run).toMatchObject({ status: 'failed', error: cause })
    expect(share.openedFileIds).toHaveLength(1)
  })
})
