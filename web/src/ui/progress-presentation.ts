const KIB = 1024n

type Decimals = 1 | 2

interface ByteUnit {
  readonly suffix: string
  readonly decimals: Decimals
}

const PROMOTING_UNITS: readonly ByteUnit[] = [
  { suffix: 'KiB', decimals: 1 },
  { suffix: 'MiB', decimals: 1 },
  { suffix: 'GiB', decimals: 2 },
]

const LARGEST_UNIT: ByteUnit = { suffix: 'TiB', decimals: 2 }

function decimalScale(decimals: Decimals): bigint {
  return decimals === 1 ? 10n : 100n
}

function roundScaled(bytes: bigint, divisor: bigint, decimals: Decimals): bigint {
  const scale = decimalScale(decimals)
  return (bytes * scale + divisor / 2n) / divisor
}

function formatScaled(rounded: bigint, unit: ByteUnit): string {
  const scale = decimalScale(unit.decimals)
  const whole = rounded / scale
  const frac = (rounded % scale).toString().padStart(unit.decimals, '0')
  return `${whole}.${frac} ${unit.suffix}`
}

/**
 * Formats a byte count using IEC binary units (`B`, `KiB`, `MiB`, `GiB`, `TiB`),
 * matching desktop and CLI by promoting values whose rounded display reaches 1024.
 */
export function formatBytes(bytes: bigint): string {
  const total = bytes < 0n ? 0n : bytes
  if (total < KIB) return `${total} B`
  let divisor = KIB
  for (const unit of PROMOTING_UNITS) {
    const rounded = roundScaled(total, divisor, unit.decimals)
    if (rounded < KIB * decimalScale(unit.decimals)) {
      return formatScaled(rounded, unit)
    }
    divisor *= KIB
  }
  return formatScaled(roundScaled(total, divisor, LARGEST_UNIT.decimals), LARGEST_UNIT)
}
