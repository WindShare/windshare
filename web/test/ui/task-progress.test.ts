import { describe, expect, it } from 'vitest'
import { initialReceiveState, transitionReceiveState } from '../../src/transfer/state'
import { taskFixture } from '../../src/ui/tasks/fixtures'
import { presentTaskProgress } from '../../src/ui/tasks/progress'

const MIB = 1024n * 1024n
const GIB = 1024n * MIB

describe('presentTaskProgress byte rounding semantics', () => {
  it('truncates unfinished numerators so exact-unit totals do not prematurely display full', () => {
    const base = taskFixture().progress!
    const total = 2n * GIB
    const received = total - 5n * MIB
    const presented = presentTaskProgress(taskFixture({
      progress: {
        ...base,
        discovery: 'complete',
        discoveredFiles: 1,
        discoveredBytes: total,
        materializedBytes: received,
        writtenBytes: received,
        completedFiles: 0,
        completedBytes: 0n,
      },
    }))
    expect(presented?.percentage).toBe(99)
    expect(presented?.label).toContain('1.99 GB / 2.00 GB')
  })

  it('truncates open-discovery lower bounds downward instead of overstating discovered bytes', () => {
    const base = taskFixture().progress!
    const discovered = 1_500_000_000n // ~1.39698 GiB -> 1.39 GB floor vs 1.40 GB half-up
    const presented = presentTaskProgress(taskFixture({
      progress: {
        ...base,
        discovery: 'open',
        discoveredFiles: 4,
        discoveredBytes: discovered,
        materializedBytes: 1_500_000_000n,
        writtenBytes: 1_500_000_000n,
        completedFiles: 2,
        completedBytes: 1_500_000_000n,
      },
    }))
    expect(presented?.details[0]).toContain('1.39 GB')
    expect(presented?.details[0]).not.toContain('1.40 GB')
  })

  it('keeps completed-file and attempt-written totals consistent with total size on finished tasks', () => {
    const base = taskFixture().progress!
    const size = 1_500_000_000n // 1.40 GB under formatBytes, 1.39 GB under formatBytesFloor
    const saved = transitionReceiveState(initialReceiveState('done'), {
      kind: 'saved',
      savedFiles: 1n,
      savedBytes: size,
    })
    const presented = presentTaskProgress(taskFixture({
      lifecycle: saved,
      completeness: 'complete',
      publication: 'saved',
      progress: {
        ...base,
        discovery: 'complete',
        discoveredFiles: 1,
        discoveredBytes: size,
        materializedBytes: size,
        writtenBytes: size,
        completedFiles: 1,
        completedBytes: size,
      },
    }))
    expect(presented?.details[0]).toContain('1.40 GB')
    expect(presented?.details[1]).toContain('1.40 GB')
    expect(presented?.details[2]).toContain('1.40 GB')
  })

  it('formats paused retained bytes consistently before and after reload', () => {
    const retained = 1_500_000_000n
    const paused = transitionReceiveState(initialReceiveState('paused'), {
      kind: 'paused',
      reason: 'user',
      completedFiles: 1n,
      completedBytes: retained,
      retainedBytes: retained,
    })
    const base = taskFixture().progress!
    const livePaused = presentTaskProgress(taskFixture({
      lifecycle: paused,
      progress: {
        ...base,
        transferJobId: 'job-1',
        discovery: 'open',
        discoveredFiles: 0,
        discoveredBytes: 0n,
      },
    }))
    const reloadedPaused = presentTaskProgress(taskFixture({
      lifecycle: paused,
      progress: null,
    }))
    expect(livePaused?.label).toContain('1.39 GB')
    expect(reloadedPaused?.label).toContain('1.39 GB')
  })
})
