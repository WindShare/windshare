import assert from 'node:assert/strict'
import test from 'node:test'
import { chartScale, numericMaximum } from '../network/trends/chart/scale.ts'
import { trendClock } from '../network/trends/time.ts'

test('peak and average rates share a floor with the preview for control traffic', () => {
  const egress = 5_000
  const points = [null, { values: { egress, average: 2_500 } }]
  const scale = chartScale({ range: 'hours', points }, ['egress', 'average'])
  assert.equal(scale.rate, numericMaximum('egress', egress))
  assert.equal(scale.fraction('egress', egress), 0.005)
  assert.equal(scale.fraction('average', 2_500), 0.0025)
  assert.equal(scale.fraction('egress', 0), 0)
  assert.equal(scale.volume, undefined)
})

test('busy rates expand together while an isolated incident keeps its own scale', () => {
  const points = [{ values: { egress: 200_000_000, average: 50_000_000, requests: 10_000, errors: 1 } }]
  const scale = chartScale({ range: 'hours', points }, ['average', 'egress', 'requests', 'errors'])
  assert.equal(scale.rate, 200_000_000)
  assert.equal(scale.fraction('average', 50_000_000), 0.25)
  assert.equal(scale.fraction('errors', 1), 1)
  assert.equal(numericMaximum('sessions', 1), 1)
})

test('byte scales respect bucket duration, sparse accounting, and exact totals above safe integer range', () => {
  const scale = (range, values) => chartScale({ range, points: [{ values }] }, ['egress', 'volume', 'recorded'])
  const empty = scale('days', {})
  assert.equal(empty.rate, undefined)
  assert.equal(empty.volume, undefined)
  const hourly = scale('hours', { volume: 0n })
  const daily = scale('days', { recorded: 1n })
  assert.ok(hourly.volume > 0n && hourly.volume < daily.volume)
  assert.equal(daily.rate, undefined)
  const huge = 2n ** 53n
  const paired = scale('days', { volume: huge, recorded: huge + 1n })
  assert.ok(paired.volume >= huge + 1n)
  assert.equal(paired.fraction('volume', huge), paired.fraction('recorded', huge))
})

test('local hours agree with minutes across midnight without changing UTC accounting dates', () => {
  const start = Date.UTC(2026, 11, 31, 20) / 1000
  for (const locale of ['zh-CN', 'en']) {
    const clock = (range, zone) => trendClock(locale, range, zone)
    const local = clock('hours', 'Asia/Kolkata')
    const utc = clock('hours', 'UTC')
    assert.equal(local.tick(start), clock('live', 'Asia/Kolkata').tick(start))
    assert.notEqual(local.tick(start), utc.tick(start))
    assert.equal(local.reference(start), utc.reference(start))
    assert.equal(clock('days', 'Asia/Kolkata').stamp(start), clock('days', 'UTC').stamp(start))
  }
})

test('repeated local hours keep distinct offsets and UTC references', () => {
  const clock = trendClock('en', 'hours', 'America/New_York')
  const first = Date.UTC(2026, 10, 1, 5) / 1000
  const second = first + 3600
  assert.equal(clock.tick(first), clock.tick(second))
  assert.notEqual(clock.stamp(first), clock.stamp(second))
  assert.notEqual(clock.reference(first), clock.reference(second))
})
