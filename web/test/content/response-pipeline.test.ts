import { expect, it } from 'vitest'
import { pipeline } from '../../../testdata/transfer/delivery.json'
import { EVIDENCE_LIFETIME_MILLISECONDS, INITIAL_BLOCK_MILLISECONDS } from '../../src/content/scheduling/completion'
import { BlockReceiveWindow, type BlockReceivePermit } from '../../src/content/scheduling/receive-window'
import { LaneRequests } from '../../src/content/scheduling/requests'

it.each(pipeline.queues)('prices concurrent requests on $name', async q => {
  let now = 0
  const content = new BlockReceiveWindow(() => now)
  const reserve = () => content.tryAcquire(pipeline.bytes)!
  const deliver = (p: BlockReceivePermit, delay: number) => {
    now += delay
    p.complete()
    p.close()
  }
  const requests = new LaneRequests({ now: () => now })
  requests.add({ id: 1, epoch: 0, route: 'direct', content })
  await requests.run({ kind: 'open_revisions' }, async () => deliver(reserve(), q.latencyMs))
  requests.add({ id: 2, epoch: 0, route: 'application-relay' })
  const first = reserve(), second = reserve()
  deliver(first, q.latencyMs)
  deliver(second, q.spacingMs)
  const pending = Array.from({ length: q.pending }, () => content.tryAcquire(q.pendingBytes)!)
  const initial = content.estimateQueueMilliseconds()
  now += q.ageMs
  const queue = content.estimateQueueMilliseconds()
  expect(queue).toBeLessThan(initial)
  expect(queue).toBeGreaterThanOrEqual(q.minMs)
  expect(queue).toBeLessThanOrEqual(q.maxMs)
  const selected = await requests.run({ kind: 'open_revisions' }, async ({ laneId }) => laneId)
  expect(selected).toBe(1)
  requests.close()
  for (const p of pending) p.close()
  expect(content.estimateQueueMilliseconds()).toBe(0)
  const large = content.tryAcquire(1 << 20)!
  now += q.ageMs
  expect(content.estimateQueueMilliseconds()).toBe(INITIAL_BLOCK_MILLISECONDS)
  large.close()
})

it('fills a distant link with short replies without granting service evidence', () => {
  const r = pipeline.stream
  let now = 0, free = 0
  const content = new BlockReceiveWindow(() => now)
  const pending: { permit: BlockReceivePermit; due: number }[] = []
  for (let left = r.blocks; left > 0; left--) {
    while (pending.length < Math.min(left, r.parallel) && content.available) {
      free = Math.max(free, now + r.latencyMs) + r.serviceMs
      pending.push({ permit: content.tryAcquire(r.bytes)!, due: free })
    }
    const next = pending.shift()!
    now = next.due
    next.permit.complete()
    next.permit.close()
    expect(content.load().sample.kind).toBe('response')
  }
  expect(now).toBeLessThanOrEqual(r.maxMs)
  now += 2 * EVIDENCE_LIFETIME_MILLISECONDS
  const cold = content.tryAcquire(r.bytes)!
  expect(content.available).toBe(false)
  cold.close()
})
