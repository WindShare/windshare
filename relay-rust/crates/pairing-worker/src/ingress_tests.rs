use super::*;
const ALLOWED: &str = "https://primary.test,https://backup.test";
const SENDER: &str = "/v1/pairing/sender";
const JOIN: &str = "/v1/pairing/join";

#[test]
fn native_sender_and_both_browser_origins_share_the_anonymous_policy() {
    let source = SourceBucket::from_ip("192.0.2.5".parse().unwrap());
    let sender = Endpoint::resolve(SENDER, None, ALLOWED, false).unwrap();
    assert!(
        matches!(sender.admission(source), Admission::Sender(s, Grant::Anonymous) if s == source)
    );
    for origin in ALLOWED.split(',') {
        let join = Endpoint::resolve(JOIN, Some(origin), ALLOWED, false).unwrap();
        assert!(matches!(join.admission(source), Admission::Join(s) if s == source));
    }
}

#[test]
fn untrusted_origins_credentials_and_unrelated_paths_are_rejected() {
    for path in [SENDER, JOIN] {
        for origin in ["", "null", "https://primary.test.attacker.test"] {
            assert_eq!(
                Endpoint::resolve(path, Some(origin), ALLOWED, false),
                Err(403)
            );
        }
        assert_eq!(Endpoint::resolve(path, None, ALLOWED, true), Err(403));
    }
    assert_eq!(
        Endpoint::resolve("/v1/pairing/", None, ALLOWED, false),
        Err(404)
    );
}
