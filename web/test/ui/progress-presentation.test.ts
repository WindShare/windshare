import { describe, expect, it } from 'vitest'
import { formatBytes } from '../../src/ui/progress-presentation'

const U64_MAX = (1n << 64n) - 1n

describe('formatBytes', () => {
  it('renders exact bytes and IEC binary units with half-up rounding', () => {
    expect(formatBytes(-1n)).toBe('0 B')
    expect(formatBytes(0n)).toBe('0 B')
    expect(formatBytes(512n)).toBe('512 B')
    expect(formatBytes(1023n)).toBe('1023 B')
    expect(formatBytes(1024n)).toBe('1.0 KiB')
    expect(formatBytes(1280n)).toBe('1.3 KiB')
    expect(formatBytes(1536n)).toBe('1.5 KiB')
    expect(formatBytes(1_572_864n)).toBe('1.5 MiB')
    expect(formatBytes(12n * 1024n * 1024n)).toBe('12.0 MiB')
    expect(formatBytes(1_079_110_533n)).toBe('1.00 GiB')
    expect(formatBytes(1_079_110_534n)).toBe('1.01 GiB')
    expect(formatBytes(10n * 1024n * 1024n * 1024n)).toBe('10.00 GiB')
  })

  it('promotes rounded values at every 1024-unit boundary', () => {
    expect(formatBytes(1_048_523n)).toBe('1023.9 KiB')
    expect(formatBytes(1_048_524n)).toBe('1023.9 KiB')
    expect(formatBytes(1_048_525n)).toBe('1.0 MiB')
    expect(formatBytes(1_048_575n)).toBe('1.0 MiB')
    expect(formatBytes(1_048_576n)).toBe('1.0 MiB')

    expect(formatBytes(1_073_689_395n)).toBe('1023.9 MiB')
    expect(formatBytes(1_073_689_396n)).toBe('1.00 GiB')
    expect(formatBytes(1_073_741_823n)).toBe('1.00 GiB')
    expect(formatBytes(1_073_741_824n)).toBe('1.00 GiB')

    expect(formatBytes(1_099_506_259_066n)).toBe('1023.99 GiB')
    expect(formatBytes(1_099_506_259_067n)).toBe('1.00 TiB')
    expect(formatBytes(1_099_511_627_775n)).toBe('1.00 TiB')
    expect(formatBytes(1_099_511_627_776n)).toBe('1.00 TiB')
  })

  it('keeps single-byte rounding precision near u64::MAX', () => {
    expect(formatBytes(U64_MAX - 5_497_558_138n)).toBe('16777215.99 TiB')
    expect(formatBytes(U64_MAX - 5_497_558_137n)).toBe('16777216.00 TiB')
    expect(formatBytes(U64_MAX)).toBe('16777216.00 TiB')
  })
})
