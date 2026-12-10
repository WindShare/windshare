const BINARY_KILO = 1024n

type Decimals = 1 | 2
type ByteRounding = 'half-up' | 'floor'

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

function scaleBytes(bytes: bigint, divisor: bigint, decimals: Decimals, rounding: ByteRounding): bigint {
  const scale = decimalScale(decimals)
  if (rounding === 'half-up') {
    return (bytes * scale + divisor / 2n) / divisor
  }
  return (bytes * scale) / divisor
}

function formatScaled(scaled: bigint, unit: ByteUnit): string {
  const scale = decimalScale(unit.decimals)
  const whole = scaled / scale
  const frac = (scaled % scale).toString().padStart(unit.decimals, '0')
  return `${whole}.${frac} ${unit.suffix}`
}

function formatBytesWith(bytes: bigint, rounding: ByteRounding): string {
  const total = bytes < 0n ? 0n : bytes
  if (total < BINARY_KILO) return `${total} B`
  let divisor = BINARY_KILO
  for (const unit of PROMOTING_UNITS) {
    const scaled = scaleBytes(total, divisor, unit.decimals, rounding)
    // Under half-up, promote whenever rounding reaches 1024 so values just under
    // a boundary render as "1.0 MB" instead of "1024.0 KB". Under floor, integer
    // truncation guarantees floor(total * scale / divisor) < 1024 * scale iff
    // total < divisor * 1024, so values never promote early.
    if (scaled < BINARY_KILO * decimalScale(unit.decimals)) {
      return formatScaled(scaled, unit)
    }
    divisor *= BINARY_KILO
  }
  return formatScaled(scaleBytes(total, divisor, LARGEST_UNIT.decimals, rounding), LARGEST_UNIT)
}

/**
 * Formats consumer-facing byte sizes on a binary 1024 base using familiar
 * `B`, `KB`, `MB`, `GB`, `TB` labels (matching desktop, CLI, and Windows
 * Explorer; operator consoles and low-level limit errors retain IEC units).
 * Values whose rounded display reaches 1024 promote to the next unit.
 */
export function formatBytes(bytes: bigint): string {
  return formatBytesWith(bytes, 'half-up')
}

/**
 * Truncates downward to fixed decimals on the same 1024 binary base so lower
 * bounds (`At least ...`), unfinished progress numerators, and retained
 * resumable counts never overstate confirmed bytes.
 */
export function formatBytesFloor(bytes: bigint): string {
  return formatBytesWith(bytes, 'floor')
}

/**
 * Formats a progress byte count against an optional known exact total.
 * Unfinished or unbounded counts truncate downward so they never overstate
 * confirmed progress; counts that have reached the known total use
 * `formatBytes` to align with rounded totals and avoid boundary mismatches
 * such as `1023.9 KB / 1.0 MB`.
 */
export function formatProgressBytes(current: bigint, total: bigint | null): string {
  return total !== null && current >= total ? formatBytes(current) : formatBytesFloor(current)
}

/**
 * Formats a `current / total` progress ratio using `formatProgressBytes` for
 * the numerator and `formatBytes` for the denominator.
 */
export function formatByteProgress(current: bigint, total: bigint): string {
  return `${formatProgressBytes(current, total)} / ${formatBytes(total)}`
}

export function formatRate(bytesPerSecond: bigint): string {
  return `${formatBytes(bytesPerSecond)}/s`
}
