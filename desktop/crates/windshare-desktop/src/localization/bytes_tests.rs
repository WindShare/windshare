use super::{format_bytes, format_speed};

#[test]
fn format_bytes_renders_exact_bytes_and_scaled_units() {
    assert_eq!(format_bytes(0), "0 B");
    assert_eq!(format_bytes(512), "512 B");
    assert_eq!(format_bytes(1023), "1023 B");
    assert_eq!(format_bytes(1024), "1.0 KiB");
    assert_eq!(format_bytes(1280), "1.3 KiB");
    assert_eq!(format_bytes(1536), "1.5 KiB");
    assert_eq!(format_bytes(1_572_864), "1.5 MiB");
    assert_eq!(format_bytes(12 * 1024 * 1024), "12.0 MiB");
    assert_eq!(format_bytes(1_079_110_533), "1.00 GiB");
    assert_eq!(format_bytes(1_079_110_534), "1.01 GiB");
    assert_eq!(format_bytes(10 * 1024 * 1024 * 1024), "10.00 GiB");
}

#[test]
fn format_bytes_promotes_when_rounding_reaches_next_unit() {
    // Rounding to the displayed precision must not print a value that equals
    // the next unit ("1024.0 KiB" for values just below 1 MiB).
    assert_eq!(format_bytes(1_048_523), "1023.9 KiB");
    assert_eq!(format_bytes(1_048_524), "1023.9 KiB");
    assert_eq!(format_bytes(1_048_525), "1.0 MiB");
    assert_eq!(format_bytes(1_048_575), "1.0 MiB");
    assert_eq!(format_bytes(1_048_576), "1.0 MiB");

    assert_eq!(format_bytes(1_073_689_395), "1023.9 MiB");
    assert_eq!(format_bytes(1_073_689_396), "1.00 GiB");
    assert_eq!(format_bytes(1_073_741_823), "1.00 GiB");
    assert_eq!(format_bytes(1_073_741_824), "1.00 GiB");

    assert_eq!(format_bytes(1_099_506_259_066), "1023.99 GiB");
    assert_eq!(format_bytes(1_099_506_259_067), "1.00 TiB");
    assert_eq!(format_bytes(1_099_511_627_775), "1.00 TiB");
    assert_eq!(format_bytes(1_099_511_627_776), "1.00 TiB");
}

#[test]
fn format_bytes_stays_exact_near_u64_max() {
    // 0.005 TiB is 5_497_558_138.88 bytes; fixed-point integer rounding keeps
    // single-byte accuracy far past f64's 53-bit significand ceiling.
    assert_eq!(format_bytes(u64::MAX - 5_497_558_138), "16777215.99 TiB");
    assert_eq!(format_bytes(u64::MAX - 5_497_558_137), "16777216.00 TiB");
    assert_eq!(format_bytes(u64::MAX), "16777216.00 TiB");
}

#[test]
fn format_speed_uses_byte_formatting_with_per_second_suffix() {
    assert_eq!(format_speed(0), "0 B/s");
    assert_eq!(format_speed(1_048_575), "1.0 MiB/s");
    assert_eq!(format_speed(2 * 1024 * 1024), "2.0 MiB/s");
}
