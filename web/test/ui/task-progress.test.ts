import { describe, expect, it } from 'vitest'
import { initialReceiveState, transitionReceiveState } from '../../src/transfer/state'
import { taskFixture } from '../../src/ui/tasks/fixtures'
import { presentTask } from '../../src/ui/tasks/present'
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
    expect(presented?.details[0]).toContain('2.00 GB')
    expect(presented?.details[1]).toContain('0 B')
    expect(presented?.details[2]).toContain('1.99 GB')
    expect(presented?.details[2]).not.toContain('2.00 GB')
  })

  it('keeps mid-download detail counters aligned with floored primary progress', () => {
    const base = taskFixture().progress!
    const total = 200n * MIB
    const received = 100n * MIB + 64n * 1024n // 100.0625 MiB -> 100.0 MB floor vs 100.1 MB half-up
    const presented = presentTaskProgress(taskFixture({
      progress: {
        ...base,
        discovery: 'complete',
        discoveredFiles: 2,
        discoveredBytes: total,
        materializedBytes: received,
        writtenBytes: received,
        completedFiles: 1,
        completedBytes: received,
      },
    }))
    expect(presented?.label).toContain('100.0 MB / 200.0 MB')
    expect(presented?.details[1]).toContain('100.0 MB')
    expect(presented?.details[2]).toContain('100.0 MB')
  })

  it('truncates open-discovery lower bounds and detail counters downward instead of overstating bytes', () => {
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
    expect(presented?.label).toContain('1.39 GB')
    expect(presented?.details[0]).toContain('1.39 GB')
    expect(presented?.details[0]).not.toContain('1.40 GB')
    expect(presented?.details[1]).toContain('1.39 GB')
    expect(presented?.details[1]).not.toContain('1.40 GB')
    expect(presented?.details[2]).toContain('1.39 GB')
    expect(presented?.details[2]).not.toContain('1.40 GB')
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

  it('does not overstate attempt-written bytes on a resumed completed task', () => {
    const base = taskFixture().progress!
    const total = 2n * GIB
    const writtenThisAttempt = total - 5n * MIB
    const saved = transitionReceiveState(initialReceiveState('resumed-done'), {
      kind: 'saved',
      savedFiles: 1n,
      savedBytes: total,
    })
    const presented = presentTaskProgress(taskFixture({
      lifecycle: saved,
      completeness: 'complete',
      publication: 'saved',
      progress: {
        ...base,
        discovery: 'complete',
        discoveredFiles: 1,
        discoveredBytes: total,
        materializedBytes: total,
        writtenBytes: writtenThisAttempt,
        completedFiles: 1,
        completedBytes: total,
      },
    }))
    expect(presented?.details[0]).toContain('2.00 GB')
    expect(presented?.details[1]).toContain('2.00 GB')
    expect(presented?.details[2]).toContain('1.99 GB')
    expect(presented?.details[2]).not.toContain('2.00 GB')
  })

  it('keeps partial terminal details below total size instead of reporting full completed bytes', () => {
    const base = taskFixture().progress!
    const total = 2n * GIB
    const completed = total - 5n * MIB
    const partial = transitionReceiveState(initialReceiveState('partial'), {
      kind: 'partial',
      reason: 'failures',
      savedFiles: 1n,
      failedFiles: 1n,
    })
    const facts = taskFixture({
      lifecycle: partial,
      completeness: 'partial',
      publication: 'saved',
      progress: {
        ...base,
        discovery: 'complete',
        discoveredFiles: 2,
        discoveredBytes: total,
        materializedBytes: completed,
        writtenBytes: completed,
        completedFiles: 1,
        completedBytes: completed,
      },
    })
    const progress = presentTaskProgress(facts)
    const presented = presentTask(facts)
    expect(progress?.details[0]).toContain('2.00 GB')
    expect(progress?.details[1]).toContain('1.99 GB')
    expect(progress?.details[1]).not.toContain('2.00 GB')
    expect(progress?.details[2]).toContain('1.99 GB')
    expect(progress?.details[2]).not.toContain('2.00 GB')
    expect(presented.progress).toBeNull()
    expect(presented.details).toEqual(expect.arrayContaining([...(progress?.details ?? [])]))
  })

  it('formats paused retained and completed detail bytes consistently before and after reload', () => {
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
    expect(livePaused?.details[0]).toContain('1.39 GB')
    expect(livePaused?.details[0]).not.toContain('1.40 GB')
    expect(reloadedPaused?.label).toContain('1.39 GB')
  })
})
