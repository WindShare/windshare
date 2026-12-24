import assert from 'node:assert/strict'
import test from 'node:test'
import {
  BYTES_PER_MEGABIT,
  GIB,
  MAX_CONNECTIONS,
  MAX_DAILY_GIB,
  MAX_RATE_MBPS,
  MIN_CONNECTIONS,
  draftFromPolicy,
  formatLimit,
  parseContributionChanges,
  publicConnectionSplit,
} from '../relay/contribution-policy.ts'

test('contribution policy draft round-trips defaults, unlimited rate, zero daily budget, and decimals', () => {
  const defaults = {
    enabled: true,
    daily_bytes: null,
    bytes_per_second: null,
    connections: null,
    host_uplink: null,
  }
  const defaultDraft = draftFromPolicy(defaults)
  assert.deepEqual(defaultDraft, {
    daily_bytes: '',
    bytes_per_second: '',
    connections: '',
    host_uplink: '',
  })
  assert.deepEqual(parseContributionChanges(defaultDraft), {
    daily_bytes: null,
    bytes_per_second: null,
    connections: null,
    host_uplink: null,
  })

  const explicit = {
    enabled: true,
    daily_bytes: 20 * GIB,
    bytes_per_second: 25 * BYTES_PER_MEGABIT,
    connections: 64,
    host_uplink: null,
  }
  const draft = draftFromPolicy(explicit)
  assert.deepEqual(draft, {
    daily_bytes: '20',
    bytes_per_second: '25',
    connections: '64',
    host_uplink: '',
  })
  assert.deepEqual(parseContributionChanges(draft), {
    daily_bytes: explicit.daily_bytes,
    bytes_per_second: explicit.bytes_per_second,
    connections: explicit.connections,
    host_uplink: explicit.host_uplink,
  })

  const fractional = parseContributionChanges({
    daily_bytes: '0.5',
    bytes_per_second: '2.5',
    connections: String(MIN_CONNECTIONS),
    host_uplink: '100.5',
  })
  assert.deepEqual(fractional, {
    daily_bytes: GIB / 2,
    bytes_per_second: 312_500,
    connections: MIN_CONNECTIONS,
    host_uplink: 12_562_500,
  })

  const zeroDaily = parseContributionChanges({
    daily_bytes: '0',
    bytes_per_second: '   ',
    host_uplink: '   ',
  })
  assert.deepEqual(zeroDaily, {
    daily_bytes: 0,
    bytes_per_second: null,
    host_uplink: null,
  })
})

test('parseContributionChanges emits only edited limit fields and omits untouched fields', () => {
  assert.deepEqual(parseContributionChanges({}), {})
  assert.deepEqual(parseContributionChanges({ connections: '32' }), { connections: 32 })
  assert.deepEqual(parseContributionChanges({ connections: '  ' }), { connections: null })
  assert.deepEqual(parseContributionChanges({ daily_bytes: '' }), { daily_bytes: null })
  assert.deepEqual(parseContributionChanges({ host_uplink: '100' }), {
    host_uplink: 100 * BYTES_PER_MEGABIT,
  })
})

test('contribution policy parser enforces safe integer bounds and rejects invalid edits', () => {
  const maxValid = parseContributionChanges({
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
    { daily_bytes: '-1' },
    { daily_bytes: String(MAX_DAILY_GIB + 1) },
    { daily_bytes: '1e20' },
    { bytes_per_second: '0' },
    { bytes_per_second: '0.000003' },
    { bytes_per_second: String(MAX_RATE_MBPS + 1) },
    { connections: '0' },
    { connections: '1' },
    { connections: '1.5' },
    { connections: String(MAX_CONNECTIONS + 2) },
    { host_uplink: '0' },
    { host_uplink: '-5' },
    { host_uplink: String(MAX_RATE_MBPS + 1) },
  ]
  for (const edits of invalidCases) {
    assert.equal(parseContributionChanges(edits), null, JSON.stringify(edits))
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

test('publicConnectionSplit previews automatic and explicit caps within the node pools', () => {
  const split = (draft, connections) => publicConnectionSplit(draft, {
    defaults: { connections: 64 },
    ceiling: { connections },
    capacity: { senders: 80, receivers: 20, receiver_reserve_divisor: 4 },
  })
  for (const invalid of ['0', '1', '2.5', '64.5']) assert.equal(split(invalid, 32), null)
  assert.deepEqual(split('2'), { maxSenders: 1, reservedReceivers: 1 })
  assert.deepEqual(split('5'), { maxSenders: 3, reservedReceivers: 2 })
  assert.deepEqual(split(''), { maxSenders: 48, reservedReceivers: 16 })
  assert.deepEqual(split('', 32), { maxSenders: 24, reservedReceivers: 8 })
  assert.deepEqual(split('64', 32), { maxSenders: 24, reservedReceivers: 8 })
  assert.deepEqual(split('16', 32), { maxSenders: 12, reservedReceivers: 4 })
  assert.deepEqual(split('128'), { maxSenders: 80, reservedReceivers: 20 })
})
