use super::*;
use crate::fleet::{
    NodeState,
    topology::{Role, Spec},
};
use windshare_relay_access::usage::{
    ConnectionLoad, PoolLoad, PublicConnectionLoad, REPORT_INTERVAL_SECONDS,
};

#[path = "nodes/interval_tests.rs"]
mod interval;

const UNCHANGED_REFUSALS: ConnectionRefusals = ConnectionRefusals {
    senders: 0,
    receivers: 0,
    controls: 0,
    attempt_rate: Some(0),
    public: Some(0),
};

fn pool_snapshot() -> ConnectionLoad {
    let pool = |limit, in_use| PoolLoad {
        in_use,
        limit,
        standard_limit: limit - limit / 8,
        anonymous_limit: limit - 2 * (limit / 8),
        refusals: 1,
    };
    ConnectionLoad {
        senders: pool(512, 448),
        receivers: pool(256, 17),
        controls: pool(32, 1),
        attempt_rate_refusals: Some(2),
        public: Some(PublicConnectionLoad {
            senders: 48,
            receivers: 16,
            limit: 64,
            sender_limit: 48,
            refusals: 3,
        }),
    }
}

fn node_in_state(key: [u8; 32], state: NodeState) -> Node {
    let encoded_key = URL_SAFE_NO_PAD.encode(key);
    Node::new(
        Spec {
            node_key: encoded_key,
            alias: "skew-relay".into(),
            relay: "https://skew-relay.example".into(),
            roles: vec![Role::Relay],
            stun: vec![],
            zone: Zone::Global,
            region: "skew-test".into(),
            provider: "test".into(),
            operator: "official".into(),
            capacity_mbps: 100,
        },
        state,
        2,
    )
    .unwrap()
}

fn draining_node(key: [u8; 32]) -> Node {
    node_in_state(key, NodeState::Draining)
}

fn sign_status(
    auth: &Authority<Memory, Clock>,
    node: &SigningKey,
    id: u8,
    created_at: u64,
    applied_policy_version: u64,
    resident_shares: u64,
) -> Vec<u8> {
    sign_load(
        auth,
        node,
        id,
        created_at,
        status_load(applied_policy_version, resident_shares),
        None,
    )
}

fn status_load(applied_policy_version: u64, resident_shares: u64) -> Load {
    Load {
        relay_budget: None,
        applied_policy_version,
        resident_shares,
        active_sessions: 0,
        wire_bytes: 0,
        forwarded_bytes: 0,
        admission_refusals: 0,
        connections: Some(Box::new(pool_snapshot())),
    }
}

fn sign_load(
    auth: &Authority<Memory, Clock>,
    node: &SigningKey,
    id: u8,
    created_at: u64,
    load: Load,
    build: Option<windshare_relay_access::build::NodeBuild>,
) -> Vec<u8> {
    let report = Batch {
        id: [id; 16],
        node: node.verifying_key().to_bytes(),
        issuer: auth.signing.generation.issuer,
        created_at,
        body: ReportBody::Status {
            peak_5s_egress_bps: None,
            resident_accounts: vec![],
            build,
            load: Box::new(load),
        },
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&report).unwrap(), node)
}

fn sign_usage(
    auth: &Authority<Memory, Clock>,
    node: &SigningKey,
    id: u8,
    seq: u64,
    created_at: u64,
    records: Vec<UsageRecord>,
) -> Vec<u8> {
    let report = Batch {
        id: [id; 16],
        node: node.verifying_key().to_bytes(),
        issuer: auth.signing.generation.issuer,
        created_at,
        body: ReportBody::Usage {
            seq: NonZeroU64::new(seq).unwrap(),
            records,
        },
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&report).unwrap(), node)
}

#[test]
fn skewed_node_clocks_confirm_drain_on_receipt_time_and_survive_ntp_step_back() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[19; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &draining_node(node_key),
    )
    .unwrap();

    // Slow node clock (-240 s, inside +-300 s skew but beyond the 120 s freshness window).
    let slow_created = authority.environment.now - 240;
    let slow_receipt = authority.environment.now;
    let signed = sign_status(&authority, &node, 1, slow_created, 2, 0);
    let _ = status(&mut authority, &signed);
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert!(detail.cutoff_ready);
    let heartbeat = detail.report.unwrap().heartbeat;
    assert_eq!(heartbeat.created_at, slow_created);
    assert_eq!(heartbeat.reported_at, slow_receipt);
    authority.environment.now += 2 * REPORT_INTERVAL_SECONDS;
    assert!(
        authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );
    authority.environment.now += 1;
    assert!(
        !authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );

    authority.environment.now = slow_receipt + 3 * REPORT_INTERVAL_SECONDS;
    assert!(
        !authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .report_stale
    );
    authority.environment.now += 1;
    assert!(
        authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .report_stale
    );

    // Disabled nodes are intentionally offline and must not surface stale-heartbeat alerts.
    let disabled_key = [20; 32];
    save(
        &mut authority.store,
        &key("node", &disabled_key),
        &node_in_state(disabled_key, NodeState::Disabled),
    )
    .unwrap();
    save(
        &mut authority.store,
        &key("node-load", &disabled_key),
        &NodeHeartbeat {
            created_at: slow_created,
            reported_at: slow_receipt,
            build: None,
            load: Load {
                relay_budget: None,
                applied_policy_version: 2,
                resident_shares: 0,
                active_sessions: 0,
                wire_bytes: 0,
                forwarded_bytes: 0,
                admission_refusals: 0,
                connections: None,
            },
        },
    )
    .unwrap();
    assert!(
        !authority
            .node_by_key(&admin, &disabled_key)
            .unwrap()
            .report_stale
    );

    // Fast node clock (+240 s) confirms immediately while alive, and expires on
    // authority receipt time instead of resurrecting after the node goes silent.
    let fast_created = authority.environment.now + 240;
    let signed = sign_status(&authority, &node, 2, fast_created, 2, 0);
    let _ = status(&mut authority, &signed);
    assert!(
        authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );
    authority.environment.now += 2 * REPORT_INTERVAL_SECONDS + 1;
    assert!(fast_created.abs_diff(authority.environment.now) <= 2 * REPORT_INTERVAL_SECONDS);
    assert!(
        !authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );

    // Backward NTP step: a newer heartbeat with a smaller node created_at still
    // updates applied_policy_version and resident_shares instead of sticking on old load.
    let pre_step_created = authority.environment.now + 200;
    let signed = sign_status(&authority, &node, 3, pre_step_created, 2, 3);
    let _ = status(&mut authority, &signed);
    assert!(
        !authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );
    authority
        .set_node_policy(&admin, &node_key, NodePolicyChange::AnonymousSharing(false))
        .unwrap();
    authority.environment.now += REPORT_INTERVAL_SECONDS;
    let stepped_created = authority.environment.now;
    assert!(stepped_created < pre_step_created);
    let signed = sign_status(&authority, &node, 4, stepped_created, 3, 0);
    let _ = status(&mut authority, &signed);
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    let report = detail.report.unwrap();
    assert_eq!(report.heartbeat.created_at, stepped_created);
    assert_eq!(report.heartbeat.reported_at, authority.environment.now);
    assert_eq!(report.heartbeat.load.applied_policy_version, 3);
    assert_eq!(report.heartbeat.load.resident_shares, 0);
    assert!(detail.cutoff_ready);
}

#[test]
fn status_heartbeats_enforce_symmetric_clock_skew_while_queued_usage_retries_remain_accepted() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[23; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &draining_node(node_key),
    )
    .unwrap();

    let initial_receipt = authority.environment.now;
    let initial = sign_status(&authority, &node, 1, initial_receipt, 2, 0);
    let _ = status(&mut authority, &initial);
    authority.environment.now += 2 * REPORT_INTERVAL_SECONDS + 1;
    assert!(
        !authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .cutoff_ready
    );

    let stale_status = sign_status(
        &authority,
        &node,
        2,
        authority.environment.now - trust::CLOCK_SKEW - 1,
        2,
        0,
    );
    let future_status = sign_status(
        &authority,
        &node,
        3,
        authority.environment.now + trust::CLOCK_SKEW + 1,
        2,
        0,
    );
    let events = observability::capture_events(|| {
        for rejected in [&stale_status, &future_status] {
            let fault = authority
                .usage(rejected)
                .unwrap_err()
                .downcast::<Fault>()
                .unwrap();
            assert!(matches!(fault, Fault::Invalid));
        }
    });
    let skew_events = observability::events_named(&events, "node_report_clock_skew");
    assert_eq!(skew_events.len(), 2);
    assert_eq!(skew_events[0]["fields"]["usage"], false);
    assert_eq!(skew_events[1]["fields"]["usage"], false);
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert_eq!(
        detail.report.unwrap().heartbeat.reported_at,
        initial_receipt
    );
    assert!(!detail.cutoff_ready);

    // Delayed accounting batches from an outage older than CLOCK_SKEW are still accepted.
    let outage_created = authority.environment.now - trust::CLOCK_SKEW - 3600;
    let queued_usage = sign_usage(
        &authority,
        &node,
        4,
        1,
        outage_created,
        vec![UsageRecord {
            priority_intervals: Vec::new(),
            account: session.account,
            day: outage_created / DAY_SECONDS,
            bytes: 512,
        }],
    );
    assert_eq!(
        reply(&mut authority, &queued_usage),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
}

#[test]
fn status_heartbeats_persist_across_authority_restarts_for_liveness_and_drain_cutoff() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[29; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &draining_node(node_key),
    )
    .unwrap();

    for step in 1u8..=5 {
        if step > 1 {
            authority.environment.now += REPORT_INTERVAL_SECONDS;
        }
        let now = authority.environment.now;
        let signed = sign_status(&authority, &node, step, now, 2, 0);
        let _ = status(&mut authority, &signed);
        // Simulate Durable Object idle eviction between heartbeats by reconstructing Authority
        // from persisted storage alone.
        let store = authority.store.clone();
        authority = Authority::new(store, authority.environment, authority.signing).unwrap();

        let detail = authority.node_by_key(&admin, &node_key).unwrap();
        let report = detail.report.unwrap();
        assert_eq!(report.heartbeat.reported_at, now);
        assert_eq!(
            report.interval,
            (step > 1).then_some(IntervalReport {
                seconds: NonZeroU64::new(REPORT_INTERVAL_SECONDS).unwrap(),
                average_egress_bps: 0,
                admission_refusals: 0,
                connection_refusals: Some(UNCHANGED_REFUSALS),
            })
        );
        assert_eq!(
            report.heartbeat.load.connections.as_deref(),
            Some(&pool_snapshot())
        );
        assert!(!detail.report_stale);
        assert!(detail.cutoff_ready);
    }

    let page = authority.nodes(&admin, None).unwrap();
    assert_eq!(page.entries.len(), 1);
    assert_eq!(
        page.entries[0]
            .report
            .as_ref()
            .unwrap()
            .heartbeat
            .reported_at,
        authority.environment.now
    );
    assert!(!page.entries[0].report_stale);
    assert!(page.entries[0].cutoff_ready);
}

#[test]
fn status_interval_uses_adjacent_counters_and_node_sample_times() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[31; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &draining_node(node_key),
    )
    .unwrap();

    let start = authority.environment.now;
    // A steady node clock offset and small changes in delivery latency must
    // not skew the estimate. Invalid intervals still advance the baseline.
    for (id, sent, received, wire_bytes, expected) in [
        (1, 0, 0, 100, None),
        (2, 60, 63, 1_395_000_100, Some(186_000_000)),
        (3, 120, 120, 50, None),
        (4, 180, 180, 50, Some(0)),
        (5, 180, 181, 50, None),
        (6, 185, 186, 500_000, None),
        (7, 215, 246, 600_000, None),
        (8, 455, 486, 700_000, None),
        (9, 515, 546, 700_001, Some(1)),
    ] {
        authority.environment.now = start + received;
        let load = Load {
            admission_refusals: 10_000 + u64::from(id) * 7,
            wire_bytes,
            ..status_load(2, 0)
        };
        let signed = sign_load(&authority, &node, id, start - 120 + sent, load, None);
        let _ = status(&mut authority, &signed);
        let page = authority.nodes(&admin, None).unwrap();
        let row = &page.entries[0];
        assert!(row.cutoff_ready);
        let report = row.report.as_ref().unwrap();
        assert_eq!(
            report.interval,
            expected.map(|average_egress_bps| IntervalReport {
                seconds: NonZeroU64::new(60).unwrap(),
                average_egress_bps,
                admission_refusals: 7,
                connection_refusals: Some(UNCHANGED_REFUSALS),
            }),
            "heartbeat {id}"
        );
        assert_eq!(report.heartbeat.load.wire_bytes, wire_bytes);
    }
}

#[test]
fn interval_handles_wide_deltas_and_restarts_that_already_recovered_wire_bytes() {
    let previous = NodeHeartbeat {
        created_at: 0,
        reported_at: 0,
        build: None,
        load: Load {
            forwarded_bytes: 1,
            admission_refusals: 1,
            ..status_load(2, 0)
        },
    };
    let mut next = NodeHeartbeat {
        created_at: 64,
        reported_at: 64,
        build: None,
        load: Load {
            wire_bytes: u64::MAX,
            admission_refusals: u64::MAX,
            ..previous.load.clone()
        },
    };
    let interval = previous.interval_until(&next).unwrap();
    assert_eq!(interval.average_egress_bps(), 1 << 61);
    assert_eq!(
        interval,
        LoadInterval {
            seconds: NonZeroU64::new(64).unwrap(),
            egress_bytes: u64::MAX,
            admission_refusals: u64::MAX - 1,
            connection_refusals: Some(UNCHANGED_REFUSALS),
        }
    );
    next.load.forwarded_bytes = 0;
    assert_eq!(previous.interval_until(&next), None);
    next.load.forwarded_bytes = 1;
    next.load.admission_refusals = 0;
    assert_eq!(previous.interval_until(&next), None);
}

#[test]
fn status_heartbeats_persist_node_build_and_trace_transitions() {
    use windshare_relay_access::build::NodeBuild;

    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[31; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &node_in_state(node_key, NodeState::Active),
    )
    .unwrap();

    let first_build = NodeBuild::from_parts(
        Some("v0.1.7"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();
    let next_build =
        NodeBuild::from_parts(None, "fedcba9876543210fedcba9876543210fedcba98", true).unwrap();

    let now = authority.environment.now;
    let first_signed = sign_load(
        &authority,
        &node,
        1,
        now,
        status_load(2, 0),
        Some(first_build.clone()),
    );
    let events = observability::capture_events(|| {
        let _ = status(&mut authority, &first_signed);
    });
    let changed = observability::events_named(&events, "node_build_changed");
    assert_eq!(changed.len(), 1);
    assert_eq!(changed[0]["fields"]["current"], first_build.to_string());
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert_eq!(
        detail.report.unwrap().heartbeat.build,
        Some(first_build.clone())
    );

    // A queued accounting batch must not clear the node's reported build.
    let usage_signed = sign_usage(
        &authority,
        &node,
        2,
        1,
        now,
        vec![UsageRecord {
            priority_intervals: Vec::new(),
            account: session.account,
            day: now / DAY_SECONDS,
            bytes: 128,
        }],
    );
    assert_eq!(
        reply(&mut authority, &usage_signed),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert_eq!(
        detail.report.unwrap().heartbeat.build,
        Some(first_build.clone())
    );

    // Repeating the same build does not re-emit node_build_changed; upgrading to a new build does.
    authority.environment.now += REPORT_INTERVAL_SECONDS;
    let same_signed = sign_load(
        &authority,
        &node,
        3,
        authority.environment.now,
        status_load(2, 0),
        Some(first_build.clone()),
    );
    let same_events = observability::capture_events(|| {
        let _ = status(&mut authority, &same_signed);
    });
    assert_eq!(
        observability::events_named(&same_events, "node_build_changed").len(),
        0
    );

    authority.environment.now += REPORT_INTERVAL_SECONDS;
    let upgrade_signed = sign_load(
        &authority,
        &node,
        4,
        authority.environment.now,
        status_load(2, 0),
        Some(next_build.clone()),
    );
    let upgrade_events = observability::capture_events(|| {
        let _ = status(&mut authority, &upgrade_signed);
    });
    let upgraded = authority
        .node_by_key(&admin, &node_key)
        .unwrap()
        .report
        .unwrap();
    assert_eq!(upgraded.interval, None);
    let upgrade_changed = observability::events_named(&upgrade_events, "node_build_changed");
    assert_eq!(upgrade_changed.len(), 1);
    assert_eq!(
        upgrade_changed[0]["fields"]["previous"],
        first_build.to_string()
    );
    assert_eq!(
        upgrade_changed[0]["fields"]["current"],
        next_build.to_string()
    );
    assert_eq!(
        authority.nodes(&admin, None).unwrap().entries[0]
            .report
            .as_ref()
            .unwrap()
            .heartbeat
            .build,
        Some(next_build)
    );
}

#[test]
fn status_heartbeats_read_legacy_rows_and_reject_invalid_builds() {
    use windshare_relay_access::build::NodeBuild;

    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[33; 32]);
    let node_key = node.verifying_key().to_bytes();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &node_in_state(node_key, NodeState::Active),
    )
    .unwrap();

    // Pre-existing node-load rows written before build tracking omit `build` and stay readable.
    let legacy_row = serde_json::json!({
        "created_at": authority.environment.now,
        "reported_at": authority.environment.now,
        "load": {
            "applied_policy_version": 2,
            "resident_shares": 0,
            "active_sessions": 0,
            "wire_bytes": 0,
            "forwarded_bytes": 0,
            "admission_refusals": 0
        }
    });
    authority
        .store
        .put(&key("node-load", &node_key), &legacy_row.to_string())
        .unwrap();
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert_eq!(detail.report.unwrap().heartbeat.build, None);

    // Canonical vX.Y.Z release builds persist cleanly.
    let release = NodeBuild::from_parts(
        Some("v0.2.0"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();
    let release_signed = sign_load(
        &authority,
        &node,
        4,
        authority.environment.now,
        status_load(2, 0),
        Some(release.clone()),
    );
    let _ = status(&mut authority, &release_signed);
    let detail = authority.node_by_key(&admin, &node_key).unwrap();
    assert_eq!(
        detail.report.unwrap().heartbeat.build,
        Some(release.clone())
    );

    // Malformed builds fail deserialization as Fault::Invalid before reaching state mutation.
    for invalid_build in [
        serde_json::json!({
            "release": "v0.1.7",
            "commit": "0123456789abcdef0123456789abcdef01234567",
            "dirty": true,
        }),
        serde_json::json!({
            "release": "v0.2.0-rc.1",
            "commit": "0123456789abcdef0123456789abcdef01234567",
        }),
        serde_json::json!({
            "commit": "not-a-sha",
        }),
        serde_json::json!({
            "commit": "0123456789abcdef0123456789abcdef01234567",
            "extra": true,
        }),
    ] {
        let bad_id = [5_u8; 16];
        let raw = serde_json::json!({
            "id": bad_id,
            "node": node_key,
            "issuer": authority.signing.generation.issuer,
            "created_at": authority.environment.now,
            "body": {
                "kind": "status",
                "resident_accounts": [],
                "build": invalid_build,
                "load": {
                    "applied_policy_version": 2,
                    "resident_shares": 0,
                    "active_sessions": 0,
                    "wire_bytes": 0,
                    "forwarded_bytes": 0,
                    "admission_refusals": 0
                }
            }
        });
        let bad = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&raw).unwrap(), &node);
        let mut decode_result = None;
        let decode_events = observability::capture_events(|| {
            decode_result = Some(authority.usage(&bad));
        });
        let fault = decode_result
            .unwrap()
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(matches!(fault, Fault::Invalid));
        let decode_failed =
            observability::events_named(&decode_events, "node_report_decode_failed");
        assert_eq!(decode_failed.len(), 1);
        assert!(
            decode_failed[0]["fields"]["error"]
                .as_str()
                .is_some_and(|message| !message.is_empty())
        );
    }

    // Usage accounting batches must not carry build identity.
    let session = authority.register("source", registration(2)).unwrap();
    let usage_id = [6_u8; 16];
    let usage_with_build_raw = serde_json::json!({
        "id": usage_id,
        "node": node_key,
        "issuer": authority.signing.generation.issuer,
        "created_at": authority.environment.now,
        "body": {
            "kind": "usage",
            "seq": 1,
            "records": [{
                "account": session.account,
                "day": authority.environment.now / DAY_SECONDS,
                "bytes": 64
            }],
            "build": release
        }
    });
    let usage_with_build = trust::sign(
        USAGE_DOMAIN,
        &serde_json::to_vec(&usage_with_build_raw).unwrap(),
        &node,
    );
    let fault = authority
        .usage(&usage_with_build)
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap();
    assert!(matches!(fault, Fault::Invalid));
}

#[test]
fn community_seeds_requires_admin_skips_disabled_and_classifies_heartbeats() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();

    let denied = authority
        .community_seeds("")
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap();
    assert!(matches!(
        denied,
        Fault::Denied { reason } if reason == "administrator_session"
    ));

    let fresh_key = SigningKey::from_bytes(&[71; 32]);
    let stale_key = SigningKey::from_bytes(&[72; 32]);
    let silent_key = SigningKey::from_bytes(&[73; 32]);
    let disabled_key = SigningKey::from_bytes(&[74; 32]);

    let make = |signing: &SigningKey, alias: &str, state: NodeState| {
        let raw = signing.verifying_key().to_bytes();
        Node::new(
            Spec {
                node_key: URL_SAFE_NO_PAD.encode(raw),
                alias: alias.into(),
                relay: format!("https://{alias}.example"),
                roles: vec![Role::Relay],
                stun: vec![],
                zone: Zone::Global,
                region: "test".into(),
                provider: "test".into(),
                operator: "official".into(),
                capacity_mbps: 100,
            },
            state,
            1,
        )
        .unwrap()
    };

    for node in [
        make(&fresh_key, "fresh-node", NodeState::Active),
        make(&stale_key, "stale-node", NodeState::Active),
        make(&silent_key, "silent-node", NodeState::Canary),
        make(&disabled_key, "disabled-node", NodeState::Disabled),
    ] {
        save(&mut authority.store, &key("node", &node.key), &node).unwrap();
    }

    let stale_report = sign_status(&authority, &stale_key, 1, authority.environment.now, 1, 0);
    authority.usage(&stale_report).unwrap();

    authority.environment.now += 3 * REPORT_INTERVAL_SECONDS + 5;
    let fresh_report = sign_status(&authority, &fresh_key, 2, authority.environment.now, 1, 0);
    authority.usage(&fresh_report).unwrap();

    let mut seeds = authority.community_seeds(&admin).unwrap();
    seeds.sort_by(|left, right| left.alias.cmp(&right.alias));
    assert_eq!(
        seeds,
        vec![
            crate::nodes::SeedCandidate {
                alias: "fresh-node".into(),
                relay: "https://fresh-node.example".into(),
                state: NodeState::Active,
                heartbeat: crate::nodes::SeedHeartbeat::Fresh,
            },
            crate::nodes::SeedCandidate {
                alias: "silent-node".into(),
                relay: "https://silent-node.example".into(),
                state: NodeState::Canary,
                heartbeat: crate::nodes::SeedHeartbeat::Unreported,
            },
            crate::nodes::SeedCandidate {
                alias: "stale-node".into(),
                relay: "https://stale-node.example".into(),
                state: NodeState::Active,
                heartbeat: crate::nodes::SeedHeartbeat::Stale,
            },
        ]
    );
}
