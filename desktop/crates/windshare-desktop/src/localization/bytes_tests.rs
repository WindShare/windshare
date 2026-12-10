use super::{
    format_bytes, format_bytes_compact_floor, format_bytes_floor, format_bytes_progress,
    format_speed,
};

const MIB: u64 = 1024 * 1024;
const GIB: u64 = 1024 * MIB;

#[test]
fn format_bytes_renders_exact_bytes_and_scaled_units() {
    assert_eq!(format_bytes(0), "0 B");
    assert_eq!(format_bytes(512), "512 B");
    assert_eq!(format_bytes(1023), "1023 B");
    assert_eq!(format_bytes(1024), "1.0 KB");
    assert_eq!(format_bytes(1280), "1.3 KB");
    assert_eq!(format_bytes(1536), "1.5 KB");
    assert_eq!(format_bytes(1_572_864), "1.5 MB");
    assert_eq!(format_bytes(12 * MIB), "12.0 MB");
    assert_eq!(format_bytes(1_079_110_533), "1.00 GB");
    assert_eq!(format_bytes(1_079_110_534), "1.01 GB");
    assert_eq!(format_bytes(10 * GIB), "10.00 GB");
}

#[test]
fn format_bytes_promotes_when_rounding_reaches_next_unit() {
    // Rounding to the displayed precision must not print a value that equals
    // the next unit ("1024.0 KB" for values just below 1 MB).
    assert_eq!(format_bytes(1_048_523), "1023.9 KB");
    assert_eq!(format_bytes(1_048_524), "1023.9 KB");
    assert_eq!(format_bytes(1_048_525), "1.0 MB");
    assert_eq!(format_bytes(1_048_575), "1.0 MB");
    assert_eq!(format_bytes(1_048_576), "1.0 MB");

    assert_eq!(format_bytes(1_073_689_395), "1023.9 MB");
    assert_eq!(format_bytes(1_073_689_396), "1.00 GB");
    assert_eq!(format_bytes(1_073_741_823), "1.00 GB");
    assert_eq!(format_bytes(1_073_741_824), "1.00 GB");

    assert_eq!(format_bytes(1_099_506_259_066), "1023.99 GB");
    assert_eq!(format_bytes(1_099_506_259_067), "1.00 TB");
    assert_eq!(format_bytes(1_099_511_627_775), "1.00 TB");
    assert_eq!(format_bytes(1_099_511_627_776), "1.00 TB");
}

#[test]
fn format_bytes_floor_truncates_without_promoting_across_unit_boundaries() {
    assert_eq!(format_bytes_floor(0), "0 B");
    assert_eq!(format_bytes_floor(1023), "1023 B");
    assert_eq!(format_bytes_floor(1024), "1.0 KB");
    assert_eq!(format_bytes_floor(1280), "1.2 KB");

    assert_eq!(format_bytes_floor(1_048_575), "1023.9 KB");
    assert_eq!(format_bytes_floor(1_048_576), "1.0 MB");
    assert_eq!(format_bytes_floor(1_073_741_823), "1023.9 MB");
    assert_eq!(format_bytes_floor(1_073_741_824), "1.00 GB");
    assert_eq!(format_bytes_floor(1_099_511_627_775), "1023.99 GB");
    assert_eq!(format_bytes_floor(1_099_511_627_776), "1.00 TB");

    assert_eq!(format_bytes_floor(2 * GIB - 5 * MIB), "1.99 GB");
    assert_eq!(format_bytes_floor(10 * GIB - 1), "9.99 GB");
    assert_eq!(format_bytes_floor(u64::MAX), "16777215.99 TB");
}

#[test]
fn format_bytes_compact_floor_trims_trailing_zeros_conservatively() {
    assert_eq!(format_bytes_compact_floor(0), "0 B");
    assert_eq!(format_bytes_compact_floor(512), "512 B");
    assert_eq!(format_bytes_compact_floor(1024), "1 KB");
    assert_eq!(format_bytes_compact_floor(1536), "1.5 KB");
    assert_eq!(format_bytes_compact_floor(1_048_575), "1023.9 KB");
    assert_eq!(format_bytes_compact_floor(1_048_576), "1 MB");
    assert_eq!(format_bytes_compact_floor(10 * GIB), "10 GB");
    assert_eq!(format_bytes_compact_floor(10 * GIB - 1), "9.99 GB");
    assert_eq!(format_bytes_compact_floor(19 * GIB / 2), "9.5 GB");
    assert_eq!(
        format_bytes_compact_floor((105 * GIB).div_ceil(100)),
        "1.05 GB"
    );
    assert_eq!(
        format_bytes_compact_floor((945 * GIB).div_ceil(100)),
        "9.45 GB"
    );
    assert_eq!(format_bytes_compact_floor(1_932_735_284), "1.8 GB");
}

#[test]
fn format_bytes_progress_floors_incomplete_numerators_and_aligns_at_total() {
    assert_eq!(
        format_bytes_progress(2 * GIB - 5 * MIB, 2 * GIB),
        "1.99 GB / 2.00 GB"
    );
    assert_eq!(
        format_bytes_progress(1_048_574, 1_048_575),
        "1023.9 KB / 1.0 MB"
    );
    assert_eq!(
        format_bytes_progress(1_048_575, 1_048_575),
        "1.0 MB / 1.0 MB"
    );
}

#[test]
fn format_bytes_stays_exact_near_u64_max() {
    // 0.005 TiB is 5_497_558_138.88 bytes; fixed-point integer rounding keeps
    // single-byte accuracy far past f64's 53-bit significand ceiling.
    assert_eq!(format_bytes(u64::MAX - 5_497_558_138), "16777215.99 TB");
    assert_eq!(format_bytes(u64::MAX - 5_497_558_137), "16777216.00 TB");
    assert_eq!(format_bytes(u64::MAX), "16777216.00 TB");
}

#[test]
fn format_speed_uses_byte_formatting_with_per_second_suffix() {
    assert_eq!(format_speed(0), "0 B/s");
    assert_eq!(format_speed(1_048_575), "1.0 MB/s");
    assert_eq!(format_speed(2 * MIB), "2.0 MB/s");
}
