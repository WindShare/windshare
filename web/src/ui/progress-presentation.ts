const BINARY_KILO = 1024n

type Decimals = 1 | 2

interface ByteUnit {
  readonly suffix: string
  readonly decimals: Decimals
}

const PROMOTING_UNITS: readonly ByteUnit[] = [
  { suffix: 'KB', decimals: 1 },
  { suffix: 'MB', decimals: 1 },
  { suffix: 'GB', decimals: 2 },
]

const LARGEST_UNIT: ByteUnit = { suffix: 'TB', decimals: 2 }

function decimalScale(decimals: Decimals): bigint {
  return decimals === 1 ? 10n : 100n
}

function roundScaled(bytes: bigint, divisor: bigint, decimals: Decimals): bigint {
  const scale = decimalScale(decimals)
  return (bytes * scale + divisor / 2n) / divisor
}

function floorScaled(bytes: bigint, divisor: bigint, decimals: Decimals): bigint {
  const scale = decimalScale(decimals)
  return (bytes * scale) / divisor
}

function formatScaled(scaled: bigint, unit: ByteUnit): string {
  const scale = decimalScale(unit.decimals)
  const whole = scaled / scale
  const frac = (scaled % scale).toString().padStart(unit.decimals, '0')
  return `${whole}.${frac} ${unit.suffix}`
}

/**
 * Formats consumer-facing byte sizes on a binary 1024 base using familiar
 * `B`, `KB`, `MB`, `GB`, `TB` labels (matching desktop, CLI, and Windows
 * Explorer; operator consoles and low-level limit errors retain IEC units).
 * Values whose rounded display reaches 1024 promote to the next unit.
 */
export function formatBytes(bytes: bigint): string {
  const total = bytes < 0n ? 0n : bytes
  if (total < BINARY_KILO) return `${total} B`
  let divisor = BINARY_KILO
  for (const unit of PROMOTING_UNITS) {
    const rounded = roundScaled(total, divisor, unit.decimals)
    if (rounded < BINARY_KILO * decimalScale(unit.decimals)) {
      return formatScaled(rounded, unit)
    }
    divisor *= BINARY_KILO
  }
  return formatScaled(roundScaled(total, divisor, LARGEST_UNIT.decimals), LARGEST_UNIT)
}

/**
 * Truncates downward to fixed decimals on the same 1024 binary base so lower
 * bounds (`At least ...`), unfinished progress numerators, and retained
 * resumable counts never overstate confirmed bytes.
 */
export function formatBytesFloor(bytes: bigint): string {
  const total = bytes < 0n ? 0n : bytes
  if (total < BINARY_KILO) return `${total} B`
  let divisor = BINARY_KILO
  for (const unit of PROMOTING_UNITS) {
    // Truncation never rounds up to 1024 in the current unit, so raw value
    // thresholds select the target unit directly.
    const nextDivisor = divisor * BINARY_KILO
    if (total < nextDivisor) {
      return formatScaled(floorScaled(total, divisor, unit.decimals), unit)
    }
    divisor = nextDivisor
  }
  return formatScaled(floorScaled(total, divisor, LARGEST_UNIT.decimals), LARGEST_UNIT)
}

/**
 * Formats a `current / total` progress ratio. Unfinished numerators truncate
 * downward so exact-unit totals do not prematurely report full, while completed
 * ratios format both sides with `formatBytes` to prevent boundary mismatches
 * such as `1023.9 KB / 1.0 MB`.
 */
export function formatByteProgress(current: bigint, total: bigint): string {
  const formattedCurrent = current < total ? formatBytesFloor(current) : formatBytes(current)
  return `${formattedCurrent} / ${formatBytes(total)}`
}
