import assert from 'node:assert/strict'
import test from 'node:test'
import {
  BYTES_PER_MEGABIT,
  GIB,
  MAX_CONNECTIONS,
  MAX_DAILY_GIB,
  MAX_RATE_MBPS,
  draftFromPolicy,
  formatLimit,
  hasLimitChanges,
  parseContributionDraft,
} from '../relay/contribution-policy.ts'

test('contribution policy draft round-trips defaults, unlimited rate, zero daily budget, and decimals', () => {
  const defaults = {
    enabled: true,
    daily_bytes: null,
    bytes_per_second: null,
    connections: 64,
    host_uplink: null,
  }
  const defaultDraft = draftFromPolicy(defaults)
  assert.deepEqual(defaultDraft, {
    enabled: true,
    daily_bytes: '',
    bytes_per_second: '',
    connections: '64',
    host_uplink: '',
  })
  assert.deepEqual(parseContributionDraft(defaultDraft), defaults)

  const explicit = {
    enabled: true,
    daily_bytes: 20 * GIB,
    bytes_per_second: 25 * BYTES_PER_MEGABIT,
    connections: 64,
    host_uplink: null,
  }
  const draft = draftFromPolicy(explicit)
  assert.deepEqual(draft, {
    enabled: true,
    daily_bytes: '20',
    bytes_per_second: '25',
    connections: '64',
    host_uplink: '',
  })
  assert.deepEqual(parseContributionDraft(draft), explicit)

  const fractional = parseContributionDraft({
    enabled: false,
    daily_bytes: '0.5',
    bytes_per_second: '2.5',
    connections: '1',
    host_uplink: '100.5',
  })
  assert.deepEqual(fractional, {
    enabled: false,
    daily_bytes: GIB / 2,
    bytes_per_second: 312_500,
    connections: 1,
    host_uplink: 12_562_500,
  })

  const zeroDaily = parseContributionDraft({
    ...draft,
    daily_bytes: '0',
    bytes_per_second: '   ',
    host_uplink: '   ',
  })
  assert.deepEqual(zeroDaily, {
    ...explicit,
    daily_bytes: 0,
    bytes_per_second: null,
    host_uplink: null,
  })
})

test('contribution policy parser enforces safe integer bounds and rejects invalid drafts', () => {
  const valid = {
    enabled: true,
    daily_bytes: '',
    bytes_per_second: '',
    connections: '64',
    host_uplink: '',
  }

  const maxValid = parseContributionDraft({
    enabled: true,
    daily_bytes: String(MAX_DAILY_GIB),
    bytes_per_second: String(MAX_RATE_MBPS),
    connections: String(MAX_CONNECTIONS),
    host_uplink: String(MAX_RATE_MBPS),
  })
  assert.ok(maxValid)
  assert.equal(Number.isSafeInteger(maxValid.daily_bytes), true)
  assert.equal(Number.isSafeInteger(maxValid.bytes_per_second), true)
  assert.equal(Number.isSafeInteger(maxValid.connections), true)
  assert.equal(Number.isSafeInteger(maxValid.host_uplink), true)

  const invalidCases = [
    { ...valid, daily_bytes: '-1' },
    { ...valid, daily_bytes: String(MAX_DAILY_GIB + 1) },
    { ...valid, daily_bytes: '1e20' },
    { ...valid, bytes_per_second: '0' },
    { ...valid, bytes_per_second: '0.000003' },
    { ...valid, bytes_per_second: String(MAX_RATE_MBPS + 1) },
    { ...valid, connections: '' },
    { ...valid, connections: '0' },
    { ...valid, connections: '1.5' },
    { ...valid, connections: String(MAX_CONNECTIONS + 2) },
    { ...valid, host_uplink: '0' },
    { ...valid, host_uplink: '-5' },
    { ...valid, host_uplink: String(MAX_RATE_MBPS + 1) },
  ]
  for (const draft of invalidCases) {
    assert.equal(parseContributionDraft(draft), null, JSON.stringify(draft))
  }
})

test('formatLimit rounds fractional values with optional units and preserves non-zero floors', () => {
  assert.equal(formatLimit(500_000_000_000, GIB, 'GiB', 'en'), '465.66 GiB')
  assert.equal(formatLimit(20 * GIB, GIB, undefined, 'en'), '20')
  assert.equal(formatLimit(1_000_000_000_000 / 60, GIB, undefined, 'en'), '15.52')
  assert.equal(formatLimit(10 * GIB, GIB, 'GiB', 'en'), '10 GiB')
  assert.equal(formatLimit(0, GIB, 'GiB', 'en'), '0 GiB')
  assert.equal(formatLimit(1024, GIB, 'GiB', 'en'), '< 0.01 GiB')
  assert.equal(formatLimit(12_500_000, BYTES_PER_MEGABIT, 'Mbps', 'en'), '100 Mbps')
  assert.equal(formatLimit(10_485_760, BYTES_PER_MEGABIT, 'Mbps', 'en'), '83.89 Mbps')
  assert.equal(formatLimit(100, BYTES_PER_MEGABIT, 'Mbps', 'en'), '< 0.01 Mbps')
  assert.equal(formatLimit(64, 1, undefined, 'en'), '64')
  assert.equal(formatLimit(1024, 1, undefined, 'en'), '1,024')
})

test('hasLimitChanges compares only numeric limit drafts against saved policy', () => {
  const saved = {
    enabled: true,
    daily_bytes: null,
    bytes_per_second: null,
    connections: 64,
    host_uplink: null,
  }
  const clean = draftFromPolicy(saved)
  assert.equal(hasLimitChanges(saved, clean), false)
  assert.equal(hasLimitChanges(saved, { ...clean, enabled: false }), false)
  assert.equal(hasLimitChanges(saved, { ...clean, daily_bytes: '   ', bytes_per_second: ' ' }), false)
  assert.equal(hasLimitChanges(saved, { ...clean, daily_bytes: '20' }), true)
  assert.equal(hasLimitChanges(saved, { ...clean, bytes_per_second: '15' }), true)
  assert.equal(hasLimitChanges(saved, { ...clean, connections: '32' }), true)
  assert.equal(hasLimitChanges(saved, { ...clean, host_uplink: '100' }), true)
})
