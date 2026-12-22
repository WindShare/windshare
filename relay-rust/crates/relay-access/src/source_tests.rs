use super::*;
use alloc::string::String;
use core::fmt::Write as _;

fn hex(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for byte in bytes {
        let _ = write!(&mut out, "{byte:02x}");
    }
    out
}

#[test]
fn source_bucket_folds_mapped_ipv4_and_ipv6_64_as_copy_values() {
    let v4 = SourceBucket::from_ip("192.0.2.128".parse().unwrap());
    let mapped = SourceBucket::from_ip("::ffff:192.0.2.128".parse().unwrap());
    assert_eq!(v4, mapped);
    assert_eq!(v4.to_string(), "192.0.2.128");

    let v6_a = SourceBucket::from_ip("2001:db8:1:2::1".parse().unwrap());
    let v6_b = SourceBucket::from_ip("2001:0DB8:0001:0002:abcd:ef01:2345:6789".parse().unwrap());
    let v6_other = SourceBucket::from_ip("2001:db8:1:3::1".parse().unwrap());
    assert_eq!(v6_a, v6_b);
    assert_ne!(v6_a, v6_other);
    assert_eq!(v6_a.to_string(), "2001:0db8:0001:0002::/64");
}

#[test]
fn bucket_ip_preserves_ipv4_unwraps_mapped_ipv6_and_folds_ipv6_to_64() {
    assert_eq!(bucket_ip("203.0.113.42".parse().unwrap()), "203.0.113.42");
    assert_eq!(
        bucket_ip("::ffff:192.0.2.128".parse().unwrap()),
        "192.0.2.128"
    );
    assert_eq!(
        bucket_ip("0:0:0:0:0:ffff:c000:0280".parse().unwrap()),
        "192.0.2.128"
    );
    assert_eq!(
        bucket_ip("2001:db8:1:2::1".parse().unwrap()),
        "2001:0db8:0001:0002::/64"
    );
    assert_eq!(
        bucket_ip("2001:0DB8:0001:0002:abcd:ef01:2345:6789".parse().unwrap()),
        "2001:0db8:0001:0002::/64"
    );
    assert_eq!(
        bucket_ip("2001:db8:1:3::1".parse().unwrap()),
        "2001:0db8:0001:0003::/64"
    );
    assert_eq!(
        bucket_ip("::1".parse().unwrap()),
        "0000:0000:0000:0000::/64"
    );
    assert_eq!(
        bucket_ip("2001:db8::".parse().unwrap()),
        "2001:0db8:0000:0000::/64"
    );
}

#[test]
fn normalize_ip_header_trims_valid_addresses_and_rejects_invalid_values() {
    assert_eq!(
        normalize_ip_header(Some(" 2001:db8:a:b::99 ")).as_deref(),
        Some("2001:0db8:000a:000b::/64")
    );
    assert_eq!(
        normalize_ip_header(Some("::ffff:203.0.113.9")).as_deref(),
        Some("203.0.113.9")
    );
    assert_eq!(normalize_ip_header(None), None);
    assert_eq!(normalize_ip_header(Some("")), None);
    assert_eq!(normalize_ip_header(Some("not-an-ip")), None);
}

#[test]
fn hmac_sha256_matches_rfc_4231_test_vectors() {
    // RFC 4231 Test Case 1
    let key1 = [0x0b_u8; 20];
    assert_eq!(
        hex(&hmac_sha256(&key1, &[b"Hi There"])),
        "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7"
    );

    // RFC 4231 Test Case 2 (split across multiple parts)
    assert_eq!(
        hex(&hmac_sha256(
            b"Jefe",
            &[b"what do ya want ", b"for nothing?"]
        )),
        "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
    );

    // RFC 4231 Test Case 6 (key longer than 64-byte SHA-256 block)
    let key6 = [0xaa_u8; 131];
    assert_eq!(
        hex(&hmac_sha256(
            &key6,
            &[b"Test Using Larger Than Block-Size Key - Hash Key First"]
        )),
        "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54"
    );
}

#[test]
fn daily_bucket_digest_separates_keys_domains_days_and_identities() {
    let key_a = [0x11_u8; 32];
    let key_b = [0x22_u8; 32];
    let base = daily_bucket_digest(&key_a, b"domain-a", 100, b"203.0.113.9");
    assert_eq!(
        base,
        daily_bucket_digest(&key_a, b"domain-a", 100, b"203.0.113.9")
    );
    assert_ne!(
        base,
        daily_bucket_digest(&key_b, b"domain-a", 100, b"203.0.113.9")
    );
    assert_ne!(
        base,
        daily_bucket_digest(&key_a, b"domain-b", 100, b"203.0.113.9")
    );
    assert_ne!(
        base,
        daily_bucket_digest(&key_a, b"domain-a", 101, b"203.0.113.9")
    );
    assert_ne!(
        base,
        daily_bucket_digest(&key_a, b"domain-a", 100, b"203.0.113.10")
    );
}
