#[cfg(test)]
#[path = "bytes_tests.rs"]
mod tests;

/// Binary step (`1024`) paired with mainstream `KB`/`MB`/`GB`/`TB` labels to
/// match Windows Explorer and the official `10 * 1024^3` daily relay allowance;
/// operator consoles keep explicit IEC `KiB`/`MiB`/`GiB` units.
const KIB: u128 = 1024;

#[derive(Clone, Copy, PartialEq, Eq)]
enum Decimals {
    One,
    Two,
}

impl Decimals {
    const fn width(self) -> usize {
        match self {
            Self::One => 1,
            Self::Two => 2,
        }
    }

    const fn scale(self) -> u128 {
        match self {
            Self::One => 10,
            Self::Two => 100,
        }
    }
}

#[derive(Clone, Copy)]
enum Rounding {
    HalfUp,
    Floor,
}

#[derive(Clone, Copy)]
enum TrailingZeros {
    Fixed,
    Compact,
}

#[derive(Clone, Copy)]
struct ByteUnit {
    suffix: &'static str,
    decimals: Decimals,
}

const PROMOTING_UNITS: [ByteUnit; 3] = [
    ByteUnit {
        suffix: "KB",
        decimals: Decimals::One,
    },
    ByteUnit {
        suffix: "MB",
        decimals: Decimals::One,
    },
    ByteUnit {
        suffix: "GB",
        decimals: Decimals::Two,
    },
];

const LARGEST_UNIT: ByteUnit = ByteUnit {
    suffix: "TB",
    decimals: Decimals::Two,
};

const fn scale_bytes(bytes: u128, divisor: u128, decimals: Decimals, rounding: Rounding) -> u128 {
    let scale = decimals.scale();
    match rounding {
        // Round half-up in fixed-point integer arithmetic so large counters never
        // lose precision through f64 and promotion uses the rounded display value.
        Rounding::HalfUp => (bytes * scale + divisor / 2) / divisor,
        // Truncate down in fixed-point integer arithmetic so incomplete progress
        // numerators, saved resume counts, and remaining allowances never over-report.
        Rounding::Floor => (bytes * scale) / divisor,
    }
}

fn format_scaled(scaled: u128, unit: ByteUnit, zeros: TrailingZeros) -> String {
    let scale = unit.decimals.scale();
    let width = unit.decimals.width();
    let whole = scaled / scale;
    let frac = scaled % scale;
    match zeros {
        TrailingZeros::Compact if frac == 0 => format!("{whole} {}", unit.suffix),
        TrailingZeros::Compact if unit.decimals == Decimals::Two && frac.is_multiple_of(10) => {
            format!("{whole}.{} {}", frac / 10, unit.suffix)
        }
        TrailingZeros::Fixed | TrailingZeros::Compact => {
            format!("{whole}.{frac:0width$} {}", unit.suffix)
        }
    }
}

fn format_bytes_with(bytes: u64, rounding: Rounding, zeros: TrailingZeros) -> String {
    let total = u128::from(bytes);
    if total < KIB {
        return format!("{bytes} B");
    }
    let mut divisor = KIB;
    for unit in PROMOTING_UNITS {
        let scaled = scale_bytes(total, divisor, unit.decimals, rounding);
        // Under HalfUp, promote whenever rounding reaches 1024 so values just under
        // a boundary render as "1.0 MB" instead of "1024.0 KB". Under Floor, values
        // strictly below divisor * 1024 always stay below 1024 * scale and never promote.
        if scaled < KIB * unit.decimals.scale() {
            return format_scaled(scaled, unit, zeros);
        }
        divisor *= KIB;
    }
    let scaled = scale_bytes(total, divisor, LARGEST_UNIT.decimals, rounding);
    format_scaled(scaled, LARGEST_UNIT, zeros)
}

/// Formats an exact byte count (file sizes, completed totals, transfer denominators)
/// using binary `1024` steps with `B`/`KB`/`MB`/`GB`/`TB` labels, fixed decimals,
/// half-up rounding, and automatic promotion at `1024`.
pub fn format_bytes(bytes: u64) -> String {
    format_bytes_with(bytes, Rounding::HalfUp, TrailingZeros::Fixed)
}

/// Formats a conservative byte count (incomplete progress numerators and saved
/// resume bytes) by truncating down so displayed progress never over-reports
/// actual bytes while keeping fixed decimals for tabular alignment.
pub fn format_bytes_floor(bytes: u64) -> String {
    format_bytes_with(bytes, Rounding::Floor, TrailingZeros::Fixed)
}

/// Formats a static allowance or remaining balance by truncating down and
/// trimming redundant trailing fractional zeros (`10 GB`, `9.5 GB`, `9.99 GB`).
pub fn format_bytes_compact_floor(bytes: u64) -> String {
    format_bytes_with(bytes, Rounding::Floor, TrailingZeros::Compact)
}

/// Formats a `completed / total` byte progress pair. Incomplete numerators use
/// floor truncation so rounding up near a unit boundary does not prematurely
/// claim the denominator; once `completed >= total`, both sides use half-up
/// rounding so values just under `1024` never misalign as `1023.9 KB / 1.0 MB`.
pub fn format_bytes_progress(completed: u64, total: u64) -> String {
    let left = if completed < total {
        format_bytes_floor(completed)
    } else {
        format_bytes(completed)
    };
    format!("{left} / {}", format_bytes(total))
}

pub fn format_speed(bytes_per_second: u64) -> String {
    format!("{}/s", format_bytes(bytes_per_second))
}
