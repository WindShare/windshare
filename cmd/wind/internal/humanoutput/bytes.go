package humanoutput

import (
	"strconv"
	"strings"
)

const (
	binaryKilo = uint64(1) << 10
	binaryMega = uint64(1) << 20
	binaryGiga = uint64(1) << 30
	binaryTera = uint64(1) << 40
)

type byteDecimals uint8

const (
	oneDecimal  byteDecimals = 1
	twoDecimals byteDecimals = 2
)

func (d byteDecimals) scale() uint64 {
	if d == twoDecimals {
		return 100
	}
	return 10
}

type byteRounding uint8

const (
	byteRoundingHalfUp byteRounding = iota
	byteRoundingFloor
)

type byteTrailingZeros uint8

const (
	byteTrailingZerosFixed byteTrailingZeros = iota
	byteTrailingZerosCompact
)

type byteUnit struct {
	divisor  uint64
	suffix   string
	decimals byteDecimals
}

var promotingByteUnits = [...]byteUnit{
	{divisor: binaryKilo, suffix: "KB", decimals: oneDecimal},
	{divisor: binaryMega, suffix: "MB", decimals: oneDecimal},
	{divisor: binaryGiga, suffix: "GB", decimals: twoDecimals},
}

var largestByteUnit = byteUnit{divisor: binaryTera, suffix: "TB", decimals: twoDecimals}

func scaleByteUnit(value uint64, unit byteUnit, rounding byteRounding) (whole, frac uint64) {
	scale := unit.decimals.scale()
	whole = value / unit.divisor
	rem := value % unit.divisor
	// Decomposing value into whole and remainder keeps rem strictly below 2^40,
	// so rem*100 + divisor/2 never overflows uint64 even at math.MaxUint64.
	if rounding == byteRoundingHalfUp {
		frac = (rem*scale + unit.divisor/2) / unit.divisor
		if frac == scale {
			whole++
			frac = 0
		}
		return whole, frac
	}
	return whole, (rem * scale) / unit.divisor
}

func formatByteFraction(frac uint64, decimals byteDecimals) string {
	fracText := strconv.FormatUint(frac, 10)
	if decimals == twoDecimals && frac < 10 {
		return "0" + fracText
	}
	return fracText
}

func formatByteUnit(whole, frac uint64, unit byteUnit, zeros byteTrailingZeros) string {
	fracText := formatByteFraction(frac, unit.decimals)
	if zeros == byteTrailingZerosCompact {
		fracText = strings.TrimRight(fracText, "0")
		if fracText == "" {
			return strconv.FormatUint(whole, 10) + " " + unit.suffix
		}
	}
	return strconv.FormatUint(whole, 10) + "." + fracText + " " + unit.suffix
}

func formatBytesWith(value uint64, rounding byteRounding, zeros byteTrailingZeros) string {
	if value < binaryKilo {
		return strconv.FormatUint(value, 10) + " B"
	}
	for _, unit := range promotingByteUnits {
		whole, frac := scaleByteUnit(value, unit, rounding)
		// Under HalfUp, promote whenever rounding reaches 1024 so values just under
		// a boundary render as "1.0 MB" instead of "1024.0 KB". Under Floor, whole
		// is value/divisor, so whole < 1024 is equivalent to value < divisor*1024
		// and values never promote early.
		if whole < binaryKilo {
			return formatByteUnit(whole, frac, unit, zeros)
		}
	}
	whole, frac := scaleByteUnit(value, largestByteUnit, rounding)
	return formatByteUnit(whole, frac, largestByteUnit, zeros)
}

// FormatBytes formats consumer-facing byte sizes on a binary 1024 base using
// intuitive B/KB/MB/GB/TB labels (matching desktop, web, Windows Explorer, and
// binary daily allowances; operator consoles and low-level limit errors retain
// IEC KiB/MiB/GiB labels). Values whose rounded display reaches 1024 promote to
// the next unit without converting large counters through float64.
func FormatBytes(value uint64) string {
	return formatBytesWith(value, byteRoundingHalfUp, byteTrailingZerosFixed)
}

// formatBytesFloor truncates downward to fixed decimals so lower-bound (>=) and
// unfinished progress displays never overstate confirmed bytes.
func formatBytesFloor(value uint64) string {
	return formatBytesWith(value, byteRoundingFloor, byteTrailingZerosFixed)
}

// FormatBytesCompactFloor truncates downward and trims insignificant trailing
// fractional zeros for static balances so full binary quotas read cleanly
// (e.g. "10 GB") while any consumption conservatively drops below full ("9.99 GB").
func FormatBytesCompactFloor(value uint64) string {
	return formatBytesWith(value, byteRoundingFloor, byteTrailingZerosCompact)
}

// formatByteProgress formats a "current/total" progress ratio. Unfinished
// numerators truncate downward so exact-unit totals do not prematurely report
// full, while completed ratios use FormatBytes on both sides to prevent a
// boundary mismatch such as "1023.9 KB/1.0 MB".
func formatByteProgress(current, total uint64) string {
	if current < total {
		return formatBytesFloor(current) + "/" + FormatBytes(total)
	}
	return FormatBytes(current) + "/" + FormatBytes(total)
}

func FormatRate(bytesPerSecond uint64) string {
	return FormatBytes(bytesPerSecond) + "/s"
}
