import { describe, expect, it } from 'vitest'
import {
  formatByteProgress,
  formatBytes,
  formatBytesFloor,
  formatProgressBytes,
  formatRate,
} from '../../src/ui/progress-presentation'

const KIB = 1024n
const MIB = KIB * KIB
const GIB = MIB * KIB
const TIB = GIB * KIB
const U64_MAX = (1n << 64n) - 1n

describe('formatBytes', () => {
  it('renders exact bytes and binary KB/MB/GB/TB units with half-up rounding', () => {
    expect(formatBytes(-1n)).toBe('0 B')
    expect(formatBytes(0n)).toBe('0 B')
    expect(formatBytes(512n)).toBe('512 B')
    expect(formatBytes(1023n)).toBe('1023 B')
    expect(formatBytes(KIB)).toBe('1.0 KB')
    expect(formatBytes(1280n)).toBe('1.3 KB')
    expect(formatBytes(1536n)).toBe('1.5 KB')
    expect(formatBytes(1_572_864n)).toBe('1.5 MB')
    expect(formatBytes(12n * MIB)).toBe('12.0 MB')
    expect(formatBytes(1_079_110_533n)).toBe('1.00 GB')
    expect(formatBytes(1_079_110_534n)).toBe('1.01 GB')
    expect(formatBytes(10n * GIB)).toBe('10.00 GB')
  })

  it('promotes rounded values at every 1024-unit boundary', () => {
    expect(formatBytes(1_048_524n)).toBe('1023.9 KB')
    expect(formatBytes(1_048_525n)).toBe('1.0 MB')
    expect(formatBytes(MIB - 1n)).toBe('1.0 MB')
    expect(formatBytes(MIB)).toBe('1.0 MB')

    expect(formatBytes(1_073_689_395n)).toBe('1023.9 MB')
    expect(formatBytes(1_073_689_396n)).toBe('1.00 GB')
    expect(formatBytes(GIB - 1n)).toBe('1.00 GB')
    expect(formatBytes(GIB)).toBe('1.00 GB')

    expect(formatBytes(1_099_506_259_066n)).toBe('1023.99 GB')
    expect(formatBytes(1_099_506_259_067n)).toBe('1.00 TB')
    expect(formatBytes(TIB - 1n)).toBe('1.00 TB')
    expect(formatBytes(TIB)).toBe('1.00 TB')
  })

  it('preserves BigInt precision above Number.MAX_SAFE_INTEGER', () => {
    expect(formatBytes(U64_MAX)).toBe('16777216.00 TB')
  })
})

describe('formatBytesFloor', () => {
  it('truncates downward without ever exceeding the actual byte count or promoting early', () => {
    expect(formatBytesFloor(-1n)).toBe('0 B')
    expect(formatBytesFloor(0n)).toBe('0 B')
    expect(formatBytesFloor(1023n)).toBe('1023 B')
    expect(formatBytesFloor(KIB)).toBe('1.0 KB')
    expect(formatBytesFloor(1280n)).toBe('1.2 KB')
    expect(formatBytesFloor(1_048_525n)).toBe('1023.9 KB')
    expect(formatBytesFloor(MIB - 1n)).toBe('1023.9 KB')
    expect(formatBytesFloor(MIB)).toBe('1.0 MB')
    expect(formatBytesFloor(GIB - 1n)).toBe('1023.9 MB')
    expect(formatBytesFloor(GIB)).toBe('1.00 GB')
    expect(formatBytesFloor(1_500_000_000n)).toBe('1.39 GB')
    expect(formatBytesFloor(2n * GIB - 5n * MIB)).toBe('1.99 GB')
    expect(formatBytesFloor(TIB - 1n)).toBe('1023.99 GB')
    expect(formatBytesFloor(TIB)).toBe('1.00 TB')
    expect(formatBytesFloor(U64_MAX)).toBe('16777215.99 TB')
  })
})

describe('formatProgressBytes', () => {
  it('truncates unbounded and unfinished progress downward while rounding values that reached the known total', () => {
    expect(formatProgressBytes(1_500_000_000n, null)).toBe('1.39 GB')
    expect(formatProgressBytes(2n * GIB - 5n * MIB, 2n * GIB)).toBe('1.99 GB')
    expect(formatProgressBytes(MIB - 1n, MIB)).toBe('1023.9 KB')
    expect(formatProgressBytes(MIB - 1n, MIB - 1n)).toBe('1.0 MB')
    expect(formatProgressBytes(1_500_000_000n, 1_500_000_000n)).toBe('1.40 GB')
  })
})

describe('formatByteProgress', () => {
  it('truncates unfinished numerators and aligns completed ratios at promotion boundaries', () => {
    expect(formatByteProgress(2n * GIB - 5n * MIB, 2n * GIB)).toBe('1.99 GB / 2.00 GB')
    expect(formatByteProgress(MIB - 1n, MIB)).toBe('1023.9 KB / 1.0 MB')
    expect(formatByteProgress(MIB - 1n, MIB - 1n)).toBe('1.0 MB / 1.0 MB')
    expect(formatByteProgress(1_500_000_000n, 1_500_000_000n)).toBe('1.40 GB / 1.40 GB')
  })
})

describe('formatRate', () => {
  it('formats byte rates with the same rounding and promotion rules as formatBytes', () => {
    expect(formatRate(-1n)).toBe('0 B/s')
    expect(formatRate(0n)).toBe('0 B/s')
    expect(formatRate(MIB - 1n)).toBe('1.0 MB/s')
    expect(formatRate(2n * MIB)).toBe('2.0 MB/s')
  })
})
