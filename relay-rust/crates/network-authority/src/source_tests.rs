use super::*;

#[test]
fn forwarding_requires_an_explicit_trusted_peer_and_folds_client_ipv6_to_64() {
    assert_eq!(
        source_key(Some("192.0.2.2"), Some("203.0.113.9"), "192.0.2.1").unwrap(),
        "192.0.2.2"
    );
    assert_eq!(
        source_key(
            Some("::ffff:192.0.2.1"),
            Some("::ffff:203.0.113.9"),
            "192.0.2.1"
        )
        .unwrap(),
        "203.0.113.9"
    );
    assert_eq!(
        source_key(Some("2001:db8:1:2::1"), None, "").unwrap(),
        "2001:0db8:0001:0002::/64"
    );
    assert_eq!(
        source_key(Some("2001:0DB8:0001:0002:abcd:ef01:2345:6789"), None, "").unwrap(),
        "2001:0db8:0001:0002::/64"
    );
    // An exact IPv6 proxy match forwards and folds the client address, while a neighbor in
    // the same /64 is untrusted and collapses into its own /64 bucket.
    assert_eq!(
        source_key(
            Some("2001:0db8:1:0:0:0:0:1"),
            Some("2001:db8:cafe:babe::99"),
            "2001:db8:1::1"
        )
        .unwrap(),
        "2001:0db8:cafe:babe::/64"
    );
    assert_eq!(
        source_key(Some("2001:db8:1::2"), Some("203.0.113.9"), "2001:db8:1::1").unwrap(),
        "2001:0db8:0001:0000::/64"
    );
    assert!(source_key(Some("192.0.2.1"), None, "192.0.2.1").is_err());
    assert!(source_key(Some("192.0.2.1"), Some("forged"), "192.0.2.1").is_err());
    assert!(source_key(Some("192.0.2.1"), None, "typo").is_err());
}
