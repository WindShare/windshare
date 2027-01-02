use super::*;
use crate::accounts::ALLOWANCE_POLICY_VERSION_KEY;
use windshare_relay_access::{device_login::Invitation, usage::SignedReply};

fn signed_status_for(
    authority: &Authority<Memory, Clock>,
    node: &SigningKey,
    resident_accounts: Vec<[u8; 16]>,
    id: u8,
) -> Vec<u8> {
    let batch = Batch {
        id: [id; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: authority.environment.now,
        body: ReportBody::Status {
            peak_5s_egress_bps: None,
            resident_accounts,
            build: None,
            load: Box::new(Load {
                relay_budget: None,
                applied_policy_version: 0,
                resident_shares: 0,
                active_sessions: 1,
                wire_bytes: 0,
                forwarded_bytes: 0,
                admission_refusals: 0,
                connections: None,
            }),
        },
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), node)
}

fn decode_reply(
    authority: &Authority<Memory, Clock>,
    response: SignedReply,
) -> Reply<ReportResult> {
    let body = URL_SAFE_NO_PAD.decode(response.body).unwrap();
    serde_json::from_slice(
        trust::verify(RESPONSE_DOMAIN, &body, &authority.signing.generation.key).unwrap(),
    )
    .unwrap()
}

#[test]
fn status_reads_global_allowance_once_and_each_resident_account_once() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[31; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "read-budget");
    save(
        &mut authority.store,
        "settings",
        &Settings {
            daily_bytes: 10_000,
            ..Settings::default()
        },
    )
    .unwrap();

    let first = authority.register("s1", registration(1)).unwrap().account;
    let second = authority.register("s2", registration(2)).unwrap().account;
    let third = authority.register("s3", registration(3)).unwrap().account;
    let unknown = [0xee; 16];

    let day = authority.environment.now / DAY_SECONDS;
    let charge = Batch {
        id: [1; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: authority.environment.now,
        body: ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account: first,
                    day,
                    bytes: 1_500,
                },
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account: second,
                    day,
                    bytes: 4_000,
                },
            ],
        },
    };
    let signed_charge = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&charge).unwrap(), &node);
    authority.usage(&signed_charge).unwrap();

    let signed = signed_status_for(
        &authority,
        &node,
        vec![first, second, first, unknown, third, second],
        2,
    );
    authority.store.reset_reads();
    authority.environment.reset_now_count();

    let signed_reply = authority.usage(&signed).unwrap().reply;
    assert_eq!(authority.environment.now_calls(), 1);
    assert_eq!(authority.store.key_reads("settings"), 1);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 1);

    for existing in [first, second, third] {
        assert_eq!(authority.store.key_reads(&key("account", &existing)), 1);
        assert_eq!(
            authority
                .store
                .key_reads(&format!("{}/{day}", key("usage", &existing))),
            1
        );
    }
    assert_eq!(authority.store.key_reads(&key("account", &unknown)), 1);
    assert_eq!(
        authority
            .store
            .key_reads(&format!("{}/{day}", key("usage", &unknown))),
        0
    );

    let decoded = decode_reply(&authority, signed_reply);
    let ReportResult::Status { entitlements, .. } = decoded.result else {
        panic!("expected status reply");
    };
    assert_eq!(entitlements.len(), 3);
    for entry in &entitlements {
        assert!(entry.entitlement.valid_snapshot(decoded.issued_at));
    }
    let remaining: BTreeMap<_, _> = entitlements
        .iter()
        .map(|entry| (entry.account, entry.entitlement.remaining_bytes))
        .collect();
    assert_eq!(remaining[&first], 8_500);
    assert_eq!(remaining[&second], 6_000);
    assert_eq!(remaining[&third], 10_000);
}

#[test]
fn empty_status_skips_allowance_policy_reads() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[32; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "idle-node");

    let signed = signed_status_for(&authority, &node, vec![], 1);
    authority.store.reset_reads();
    authority.environment.reset_now_count();

    let signed_reply = authority.usage(&signed).unwrap().reply;
    assert_eq!(authority.environment.now_calls(), 1);
    assert_eq!(authority.store.key_reads("settings"), 0);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 0);
    assert!(matches!(
        decode_reply(&authority, signed_reply).result,
        ReportResult::Status { entitlements, .. } if entitlements.is_empty()
    ));
}

#[test]
fn pickup_issuance_is_independent_of_traffic_accounting_and_stops_at_certificate_expiry() {
    use windshare_relay_access::ticket::PairingTicket;

    let mut authority = fixture();
    let session = authority.register("source", registration(7)).unwrap();
    let generation = authority.signing.generation;
    let now = generation.expires_at - 1;
    authority.environment.now = now;
    authority.store.reset_reads();
    let writes = authority.store.put_count;
    let response = authority.pairing_ticket(&setup_secret(7)).unwrap();
    assert_eq!(authority.store.put_count, writes);
    assert_eq!(authority.store.key_reads("settings"), 0);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 0);
    assert!(
        !authority
            .store
            .read_counts
            .borrow()
            .keys()
            .any(|k| k.starts_with("usage/"))
    );
    let mut trusted = TrustStore::default();
    trusted.accept(generation, now).unwrap();
    let signed = URL_SAFE_NO_PAD.decode(response.ticket).unwrap();
    let ticket = PairingTicket::verify(&signed, &trusted, now).unwrap();
    assert_eq!(ticket.account, session.account);
    assert_eq!(ticket.credential, session.credential);
    assert_eq!(ticket.expires_at, generation.expires_at);
    authority.environment.now = generation.expires_at;
    assert!(authority.pairing_ticket(&setup_secret(7)).is_err());
}

#[test]
fn refresh_and_device_approval_avoid_redundant_account_reads() {
    let mut authority = fixture();
    let secret = URL_SAFE_NO_PAD.encode([7; 32]);
    let session = authority
        .register_with_password("source", registration(7), "reader", "correct horse battery")
        .unwrap();
    let account_key = key("account", &session.account);

    authority.store.reset_reads();
    authority.environment.reset_now_count();
    let refreshed = authority.refresh(&secret).unwrap();
    assert_eq!(authority.environment.now_calls(), 1);
    assert_eq!(authority.store.key_reads(&account_key), 1);
    assert_eq!(authority.store.key_reads("settings"), 1);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 1);

    let mut trusted = TrustStore::default();
    trusted
        .accept(authority.signing.generation, authority.environment.now)
        .unwrap();
    let ticket = Ticket::verify(
        &URL_SAFE_NO_PAD.decode(refreshed.ticket).unwrap(),
        &trusted,
        authority.environment.now,
    )
    .unwrap();
    assert!(ticket.grant.valid_snapshot(ticket.issued_at));

    let account = load::<Account>(&authority.store, &account_key)
        .unwrap()
        .unwrap();
    let node = SigningKey::from_bytes(&[33; 32]);
    let invite = Invitation {
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        enrollment: [9; 16],
        origin: "https://relay.example".into(),
        device: "Laptop".into(),
        code: "ABCD-EFGH".into(),
        expires_ms: (authority.environment.now + 60) * 1000,
    };
    authority.store.reset_reads();
    authority.environment.reset_now_count();
    authority.approve_device(&invite, &account).unwrap();
    assert_eq!(authority.environment.now_calls(), 1);
    assert_eq!(authority.store.key_reads(&account_key), 0);
    assert_eq!(authority.store.key_reads("settings"), 1);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 1);
}

#[test]
fn charge_usage_deduplicates_account_existence_checks_across_days() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[34; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "multi-day");
    let account = authority.register("s1", registration(8)).unwrap().account;
    let day = authority.environment.now / DAY_SECONDS;

    let batch = Batch {
        id: [4; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: authority.environment.now,
        body: ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account,
                    day: day - 1,
                    bytes: 250,
                },
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account,
                    day,
                    bytes: 750,
                },
            ],
        },
    };
    let signed = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), &node);
    authority.store.reset_reads();
    assert_eq!(
        reply(&mut authority, &signed),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    assert_eq!(authority.store.key_reads(&key("account", &account)), 1);
    assert_eq!(authority.store.key_reads(ALLOWANCE_POLICY_VERSION_KEY), 0);
    assert_eq!(authority.daily_usage_bytes(&account, day - 1).unwrap(), 250);
    assert_eq!(authority.daily_usage_bytes(&account, day).unwrap(), 750);
}

#[test]
fn entitlement_policy_clamps_valid_until_at_utc_midnight_and_rejects_version_overflow() {
    let authority = fixture();
    let near_midnight = 3 * DAY_SECONDS - 10;
    let policy = authority.entitlement_policy(near_midnight).unwrap();
    let entitlement = policy
        .evaluate(&DailyUsageRecord {
            bytes: 128,
            version: 2,
            ..Default::default()
        })
        .unwrap();
    assert_eq!(entitlement.day, 2);
    assert_eq!(entitlement.valid_until, 3 * DAY_SECONDS);
    assert!(entitlement.valid_snapshot(near_midnight));
    assert!(
        policy
            .evaluate(&DailyUsageRecord {
                bytes: 0,
                version: u64::MAX,
                ..Default::default()
            })
            .is_err()
    );
}
