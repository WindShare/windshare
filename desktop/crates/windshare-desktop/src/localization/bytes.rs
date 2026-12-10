#[cfg(test)]
#[path = "bytes_tests.rs"]
mod tests;

const BYTES_PER_KIB: u64 = 1024;
const KIB: u128 = 1024;

#[derive(Clone, Copy)]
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

const fn round_scaled(bytes: u128, divisor: u128, decimals: Decimals) -> u128 {
    let scale = decimals.scale();
    // Round half-up in fixed-point integer arithmetic so large counters never
    // lose precision through f64 and promotion uses the rounded display value.
    (bytes * scale + divisor / 2) / divisor
}

fn format_scaled(rounded: u128, unit: ByteUnit) -> String {
    let scale = unit.decimals.scale();
    let width = unit.decimals.width();
    let whole = rounded / scale;
    let frac = rounded % scale;
    format!("{whole}.{frac:0width$} {}", unit.suffix)
}

/// Formats a byte count using base-1024 units (`B`, `KB`, `MB`, `GB`, `TB`),
/// matching Windows Explorer labels while promoting values whose rounded
/// display would reach 1024 to the next unit.
pub fn format_bytes(bytes: u64) -> String {
    if bytes < BYTES_PER_KIB {
        return format!("{bytes} B");
    }
    let total = u128::from(bytes);
    let mut divisor = KIB;
    for unit in PROMOTING_UNITS {
        let rounded = round_scaled(total, divisor, unit.decimals);
        // Promote whenever rounding reaches 1024 in the current unit so values
        // just under a boundary render as "1.0 MB" instead of "1024.0 KB".
        if rounded < KIB * unit.decimals.scale() {
            return format_scaled(rounded, unit);
        }
        divisor *= KIB;
    }
    let rounded = round_scaled(total, divisor, LARGEST_UNIT.decimals);
    format_scaled(rounded, LARGEST_UNIT)
}

pub fn format_speed(bytes_per_second: u64) -> String {
    format!("{}/s", format_bytes(bytes_per_second))
}
