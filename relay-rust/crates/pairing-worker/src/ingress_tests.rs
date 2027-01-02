use super::*;
const ALLOWED: &str = "https://primary.test,https://backup.test";
const SENDER: &str = "/v1/pairing/sender";
const JOIN: &str = "/v1/pairing/join";

#[test]
fn native_sender_and_both_browser_origins_share_the_anonymous_policy() {
    let source = SourceBucket::from_ip("192.0.2.5".parse().unwrap());
    let sender = Endpoint::resolve(SENDER, None, ALLOWED, false).unwrap();
    assert!(
        matches!(sender.admission(source, None, "", 0), Some(Admission::Anonymous(s)) if s == source)
    );
    for origin in ALLOWED.split(',') {
        let join = Endpoint::resolve(JOIN, Some(origin), ALLOWED, false).unwrap();
        assert!(
            matches!(join.admission(source, None, "", 0), Some(Admission::Join(s)) if s == source)
        );
    }
}

#[test]
fn authority_contract_admits_only_the_pickup_purpose() {
    let vectors: serde_json::Value =
        serde_json::from_str(include_str!("../../../../testdata/network/authority.json")).unwrap();
    let root = vectors["root"].as_str().unwrap();
    let now = vectors["now"].as_u64().unwrap();
    let source = SourceBucket::from_ip("192.0.2.5".parse().unwrap());
    let certificate = vectors["pairing"]["certificate"].as_str().unwrap();
    let admit = |ticket: &str, time| {
        let header = format!("Bearer {ticket}.{certificate}");
        Endpoint::Sender.admission(source, Some(&header), root, time)
    };
    let ticket = vectors["pairing"]["ticket"].as_str().unwrap();
    let Some(Admission::Account {
        account,
        generation,
        expires_at,
        ..
    }) = admit(ticket, now)
    else {
        panic!("valid pairing ticket refused");
    };
    assert_eq!(serde_json::json!(account), vectors["session"]["account"]);
    assert_eq!(generation.number, 1);
    assert!(admit(ticket, expires_at).is_none());
    assert!(admit(vectors["session"]["ticket"].as_str().unwrap(), now).is_none());
    assert!(
        admit(
            vectors["noncanonical_pairing_ticket"].as_str().unwrap(),
            now
        )
        .is_none()
    );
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
    }
    assert_eq!(Endpoint::resolve(JOIN, None, ALLOWED, true), Err(403));
    let sender = Endpoint::resolve(SENDER, None, ALLOWED, true).unwrap();
    let source = SourceBucket::from_ip("192.0.2.5".parse().unwrap());
    for invalid in ["", "Bearer device", "Basic other", "Bearer xxx.yyy"] {
        assert!(sender.admission(source, Some(invalid), "", 0).is_none());
    }
    assert_eq!(
        Endpoint::resolve("/v1/pairing/", None, ALLOWED, false),
        Err(404)
    );
}
