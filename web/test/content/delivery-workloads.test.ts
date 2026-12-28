import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import workload from '../../../testdata/transfer/delivery-workloads.json'
import { SelectionPolicy } from '../../src/catalog/selection'
import { BlockBroker } from '../../src/content/broker'
import { FileGeometry } from '../../src/content/geometry'
import { LaneSet, type BlockDemand, type BlockLane, type BlockReadObserver } from '../../src/content/lane-set'
import type { BlockRecord, FileRevisionDescriptor } from '../../src/content/records'
import type { BlockRouteEligibility } from '../../src/content/route-policy'
import { delayWithAbort } from '../../src/content/scheduling/deadlines'
import { LeaseRetirementQueue, type LeaseRetirementObservation } from '../../src/content/scheduling/lease-retirement'
import { FSA_FOLDER_MAX_CONCURRENT_FILES } from '../../src/output/backends/fsa'
import { TransferJob } from '../../src/transfer/job'
import { makeShareFixture, outputFile } from '../transfer/share-fixture'
import { publicationWorkloads } from './publication-workloads'

const routes: BlockRouteEligibility = {
  active: true, allows: () => true, assertActive: () => undefined, subscribe: () => () => undefined,
}
const { fragmentBytes, framingBytes, blockBytes, fileConcurrency, commitMs } = workload

interface Path {
  route: string
  rttMs: number
  kiBps: number
  afterFirstKiBps?: number
}

class TimedLane implements BlockLane {
  readonly id: number
  readonly path: Path
  receivedBytes = 0
  peakQueueMs = 0
  #freeAt = 0

  constructor(id: number, path: Path) {
    this.id = id
    this.path = path
  }

  fetchBlock(demand: BlockDemand, signal: AbortSignal, observer?: BlockReadObserver): Promise<BlockRecord> {
    const range = demand.descriptor.geometry.blockPlaintext(demand.localBlockIndex)
    const size = Number(range.end - range.start)
    const now = Date.now()
    // Response waits overlap, but concurrent requests share one FIFO payload link.
    const ready = now + this.path.rttMs
    this.peakQueueMs = Math.max(this.peakQueueMs, this.#freeAt - ready)
    this.#freeAt = Math.max(this.#freeAt, ready)
    return new Promise((resolve, reject) => {
      const timers: ReturnType<typeof setTimeout>[] = []
      const abort = () => {
        for (const timer of timers) clearTimeout(timer)
        reject(signal.reason)
      }
      signal.addEventListener('abort', abort, { once: true })
      let rate = this.path.kiBps
      for (let left = size + framingBytes; left > 0 && rate > 0;) {
        const bytes = Math.min(fragmentBytes, left)
        left -= bytes
        const last = left === 0
        this.#freeAt += bytes * 1000 / (rate * 1024)
        timers.push(setTimeout(() => {
          this.receivedBytes += bytes
          observer?.received(bytes)
          if (last) {
            signal.removeEventListener('abort', abort)
            resolve({ ...demand, data: new Uint8Array(size) })
          }
        }, Math.ceil(this.#freeAt - now)))
        rate = this.path.afterFirstKiBps ?? rate
      }
    })
  }
}

function file(index: number, bytes: number): FileRevisionDescriptor {
  const exactSize = BigInt(bytes)
  return {
    shareInstance: new Uint8Array(16), shareInstanceId: 'share',
    fileId: new Uint8Array(16), fileIdText: String(index),
    fileRevision: new Uint8Array(16), fileRevisionText: 'revision',
    exactSize, geometry: new FileGeometry(exactSize, BigInt(blockBytes)),
  }
}

async function replay(
  paths: Path[], maxMs: number,
  transfer: (lanes: LaneSet, broker: BlockBroker, signal: AbortSignal) => Promise<void>,
) {
  const lifetime = new AbortController()
  const lanes = new LaneSet({ now: Date.now })
  const links = paths.map((path, index) => {
    if (path.route !== 'direct' && path.route !== 'application-relay') throw new Error(path.route)
    const link = new TimedLane(index + 1, path)
    lanes.add(link, path.route)
    return link
  })
  const broker = new BlockBroker(lanes)
  try {
    // Bound virtual time even if the scheduler stops making progress.
    let complete = false
    await Promise.all([
      transfer(lanes, broker, lifetime.signal).then(() => { complete = true }),
      vi.advanceTimersByTimeAsync(maxMs).then(() => {
        expect(complete, `download exceeded ${maxMs} ms, received bytes: ${links.map(l => l.receivedBytes)}`).toBe(true)
      }),
    ])
    return links
  } finally {
    lifetime.abort()
    broker.close()
    lanes.close()
  }
}

function checkRedundantBytes(links: TimedLane[], useful: number, limit: number) {
  const redundant = links.reduce((sum, link) => sum + link.receivedBytes, 0) - useful
  expect(redundant).toBeGreaterThanOrEqual(0)
  expect(redundant).toBeLessThanOrEqual(limit)
}

describe('shared delivery workloads', () => {
  beforeEach(() => { vi.useFakeTimers({ now: 0 }) })
  afterEach(() => vi.useRealTimers())

  // Earlier publication overlap changes which receipts the lane allocator
  // has seen. Keep the same delivery and redundancy budgets for both outputs.
  const scenarios: (typeof workload.folders[number] & { commitMs?: number; maxRelayBytes?: number })[] =
    [...workload.folders, ...publicationWorkloads]
  const folders = scenarios.flatMap(folder =>
    [fileConcurrency, FSA_FOLDER_MAX_CONCURRENT_FILES].map(maxConcurrentFiles => ({ ...folder, maxConcurrentFiles })))
  it.each(folders)('$name ($maxConcurrentFiles writers)', async folder => {
    const { fileBytes, fileStepBytes = 0, repeat, paths, maxMs, maxQueueMs, maxRedundantBytes } = folder
    const files = Array.from({ length: fileBytes.length * repeat }, (_, index) => ({
      seed: index + 1, name: String(index),
      bytes: new Uint8Array(fileBytes[index % fileBytes.length]! + index * fileStepBytes),
    }))
    const source = makeShareFixture(files)
    const total = files.reduce((sum, file) => sum + file.bytes.length, 0)
    const blocks = files.reduce((sum, file) => sum + Math.ceil(file.bytes.length / blockBytes), 0)
    const deadlineMs = Math.min(maxMs, folder.webPipelineMaxMs ?? maxMs)
    const retirementFailures: LeaseRetirementObservation[] = []
    const links = await replay(paths, deadlineMs, async (lanes, broker, signal) => {
      const control = (kind: 'open_revisions' | 'release_lease', requestSignal: AbortSignal) =>
        lanes.requests.run({ kind, signal: requestSignal }, ({ laneId, signal }) =>
          delayWithAbort(paths[laneId - 1]!.rttMs, signal))
      const releaseLease = (cleanup: AbortSignal) => control('release_lease', cleanup)
      // Publication need not wait for remote cleanup, but teardown must cancel it before closing lanes.
      const retirements = new LeaseRetirementQueue({
        signal,
        observe: event => {
          if (event.transition === 'abandoned' && event.reason !== 'service_closed') retirementFailures.push(event)
        },
      })
      // Revision lookahead changes which receipts are available when the next block is ranked.
      const job = new TransferJob({
        descriptor: source.descriptor, catalog: source.catalog, selection: new SelectionPolicy(true).snapshot(),
        revisions: {
          open: async (fileId, openSignal = signal) => {
            await control('open_revisions', openSignal)
            const { descriptor } = await source.revisions.open(fileId)
            return {
              descriptor: { ...descriptor, geometry: new FileGeometry(descriptor.exactSize, BigInt(blockBytes)) },
              leaseId: descriptor.fileId,
              release: async () => retirements.retire(descriptor.fileIdText, releaseLease),
            }
          },
        },
        broker: {
          readRange: (descriptor, leaseId, range, options) =>
            broker.readRouteAuthorizedRange(descriptor, leaseId, range, { ...options, routes }),
        },
        output: {
          sessionId: 'folder', capabilities: { maxConcurrentFiles: folder.maxConcurrentFiles, partialOutput: true, resumable: true },
          openFile: async () => outputFile({ commit: () => delayWithAbort(folder.commitMs ?? commitMs, signal) }),
        },
      })
      const result = await job.run(signal)
      expect(result.status).toBe('completed')
      expect(result.completedFiles).toBe(BigInt(files.length))
      expect(result.completedBytes).toBe(BigInt(total))
    })
    expect(retirementFailures).toEqual([])
    if (maxRedundantBytes !== undefined) checkRedundantBytes(links, total + blocks * framingBytes, maxRedundantBytes)
    if (folder.maxRelayBytes !== undefined) {
      const relayBytes = links.reduce((sum, link) => sum + (link.path.route === 'application-relay' ? link.receivedBytes : 0), 0)
      expect(relayBytes).toBeLessThanOrEqual(folder.maxRelayBytes)
    }
    if (maxQueueMs !== undefined) {
      for (const link of links) expect(link.peakQueueMs).toBeLessThanOrEqual(maxQueueMs)
    }
  })

  it.each(workload.streams)('$name', async ({ blocks, paths, maxMs, maxRedundantBytes, priorFileBytes }) => {
    const links = await replay(paths, maxMs, async (_, broker) => {
      if (priorFileBytes) {
        // Trickle recovery needs a known alternative. A silent path can use a cold one.
        await Promise.all(paths.map((_, i) => broker.readBlock(
          { descriptor: file(i + 1, priorFileBytes), leaseId: new Uint8Array(16), localBlockIndex: 0n }, { routes },
        )))
      }
      const descriptor = file(0, blocks * blockBytes)
      let written = 0
      for await (const slice of broker.readRouteAuthorizedRange(
        descriptor, new Uint8Array(16), { start: 0n, end: descriptor.exactSize }, { routes },
      )) {
        written += slice.data.byteLength
      }
      expect(written).toBe(blocks * blockBytes)
    })
    const useful = blocks * (blockBytes + framingBytes) + (priorFileBytes ? paths.length * (priorFileBytes + framingBytes) : 0)
    checkRedundantBytes(links, useful, maxRedundantBytes)
    // A fast finish by bypassing the impaired path would never exercise recovery.
    for (const link of links) {
      if (link.path.afterFirstKiBps !== undefined) expect(link.receivedBytes).toBeGreaterThanOrEqual(fragmentBytes)
    }
  })
})
