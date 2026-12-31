use super::*;
use windshare_relay_access::usage::{Admission, DayIntervalMs, NodePolicy};

fn signed(
    authority: &Authority<Memory, Clock>,
    node: &SigningKey,
    body: ReportBody,
    at: u64,
) -> Vec<u8> {
    let batch = Batch {
        id: [8; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: at,
        body,
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), node)
}

#[test]
fn overlapping_nodes_and_late_reports_charge_the_wall_clock_union_once() {
    let mut authority = fixture();
    let account = authority
        .register("source", registration(1))
        .unwrap()
        .account;
    let nodes = [3, 4].map(|seed| SigningKey::from_bytes(&[seed; 32]));
    for node in &nodes {
        authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    }
    let now = authority.environment.now;
    let day = now / DAY_SECONDS - 1;
    let record = |bytes, start, end| UsageRecord {
        account,
        day,
        bytes,
        priority_intervals: vec![DayIntervalMs(start, end)],
    };
    let mut submit = |node: usize, seq, records| {
        let request = signed(
            &authority,
            &nodes[node],
            ReportBody::Usage {
                seq: NonZeroU64::new(seq).unwrap(),
                records,
            },
            now,
        );
        let before = authority.store.put_count;
        reply(&mut authority, &request);
        authority.store.put_count - before
    };
    assert_eq!(submit(0, 1, vec![record(10, 70, 80), record(20, 0, 60)]), 3);
    assert_eq!(submit(1, 1, vec![record(0, 30, 75)]), 2);
    // New node sequence must advance even when the daily usage row is already complete.
    assert_eq!(submit(0, 2, vec![record(0, 40, 60)]), 1);
    assert_eq!(submit(0, 2, vec![record(0, 40, 60)]), 0);
    let daily = authority.daily_usage(&account, day).unwrap();
    assert_eq!(daily.priority_intervals, [DayIntervalMs(0, 80)]);
    assert_eq!((daily.bytes, daily.priority_ms, daily.version), (30, 80, 2));
    assert_eq!(
        authority.daily_usage(&account, day + 1).unwrap(),
        DailyUsageRecord::default()
    );
}

#[test]
fn fractional_overlap_survives_reports_until_the_last_millisecond() {
    let authority = fixture();
    let policy = authority
        .entitlement_policy(authority.environment.now)
        .unwrap();
    let mut usage = DailyUsageRecord::default();
    let limit_ms = u32::try_from(policy.daily_priority_seconds * 1_000).unwrap();
    assert!(
        usage
            .charge(1, vec![DayIntervalMs(0, limit_ms - 601)])
            .unwrap()
            .changed
    );
    assert!(
        usage
            .charge(2, vec![DayIntervalMs(limit_ms - 800, limit_ms - 1)])
            .unwrap()
            .changed
    );
    assert_eq!(usage.priority_ms, u64::from(limit_ms - 1));
    assert_eq!(
        policy.evaluate(&usage).unwrap().remaining_priority_seconds,
        1
    );
    let last = DayIntervalMs(limit_ms - 1, limit_ms);
    assert!(usage.charge(0, vec![last]).unwrap().changed);
    assert!(!usage.charge(0, vec![last]).unwrap().changed);
    assert_eq!(
        policy.evaluate(&usage).unwrap().remaining_priority_seconds,
        0
    );
    assert_eq!((usage.bytes, usage.version), (3, 3));
}

#[test]
fn exhaustion_is_observed_once_per_limit_even_on_retry() {
    let mut authority = fixture();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[7; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let limit_ms = u32::try_from(session.entitlement.remaining_priority_seconds * 1_000).unwrap();
    authority.environment.now += session.entitlement.remaining_priority_seconds + 10;
    let now = authority.environment.now;
    let events = observability::capture_events(|| {
        for (seq, bytes, priority_intervals) in [
            (1, 10, vec![DayIntervalMs(0, limit_ms + 150)]),
            (2, session.entitlement.remaining_bytes, vec![]),
            (3, 1, vec![]),
        ] {
            let request = signed(
                &authority,
                &node,
                ReportBody::Usage {
                    seq: NonZeroU64::new(seq).unwrap(),
                    records: vec![UsageRecord {
                        account: session.account,
                        day: now / DAY_SECONDS,
                        bytes,
                        priority_intervals,
                    }],
                },
                now,
            );
            reply(&mut authority, &request);
            reply(&mut authority, &request);
        }
    });
    let exhausted = observability::events_named(&events, "account_allowance_exhausted");
    assert_eq!(exhausted.len(), 2);
    assert_eq!(exhausted[0]["fields"]["observed_at"], now);
    assert_eq!(exhausted[0]["fields"]["priority_spent"], true);
    assert_eq!(exhausted[0]["fields"]["excess_priority_ms"], 150);
    assert_eq!(exhausted[1]["fields"]["data_spent"], true);
    assert_eq!(exhausted[1]["fields"]["excess_bytes"], 10);
}

#[test]
fn fragmented_day_coalesces_the_smallest_gap_and_keeps_accepting_reports() {
    let mut usage = DailyUsageRecord::default();
    let mut intervals: Vec<_> = (0..4096).map(|n| DayIntervalMs(n * 4, n * 4 + 1)).collect();
    intervals.push(DayIntervalMs(2, 3));
    let charge = usage.charge(0, intervals).unwrap();
    assert!(charge.changed);
    assert_eq!((charge.closed_gaps, charge.closed_gap_ms), (1, 1));
    assert_eq!(usage.priority_intervals.len(), 4096);
    assert_eq!(
        usage.priority_intervals[..2],
        [DayIntervalMs(0, 3), DayIntervalMs(4, 5)]
    );
    assert_eq!(usage.priority_ms, 4097);
    // Late service inside a compacted gap stays free and never charges the closed idle gap.
    assert!(!usage.charge(0, vec![DayIntervalMs(1, 2)]).unwrap().changed);
    assert_eq!(usage.priority_ms, 4097);
    assert!(usage.charge(0, vec![DayIntervalMs(5, 6)]).unwrap().changed);
    assert_eq!(usage.priority_ms, 4098);
    assert!(usage.charge(10, Vec::new()).unwrap().changed);
    let decoded: DailyUsageRecord =
        serde_json::from_slice(&serde_json::to_vec(&usage).unwrap()).unwrap();
    assert_eq!(decoded, usage);
}

#[test]
fn entitlement_lookups_are_read_only_fresh_and_private_to_enrolled_nodes() {
    let mut authority = fixture();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[13; 32]);
    let id = node.verifying_key().to_bytes();
    authority.seed_node(id, Zone::Global, "relay");
    let now = authority.environment.now;
    let missing = if session.account == [u8::MAX; 16] {
        [1; 16]
    } else {
        [u8::MAX; 16]
    };
    let mut accounts = vec![session.account, missing];
    accounts.sort_unstable();
    let body = ReportBody::EntitlementLookup { accounts };
    let request = signed(&authority, &node, body.clone(), now);
    let writes = authority.store.put_count;
    let mut entitlements = Vec::new();
    let served_events = observability::capture_events(|| {
        let ReportResult::Entitlements {
            entitlements: found,
        } = reply(&mut authority, &request)
        else {
            panic!("expected lookup reply")
        };
        entitlements = found;
    });
    assert_eq!(entitlements.len(), 1);
    assert_eq!(entitlements[0].entitlement, session.entitlement);
    let served = observability::events_named(&served_events, "node_entitlement_lookup_served");
    assert_eq!(served.len(), 1);
    assert_eq!(served[0]["level"], "DEBUG");
    assert_eq!(served[0]["fields"]["requested"], 2);
    assert_eq!(served[0]["fields"]["entitlements"], 1);
    for at in [now - trust::CLOCK_SKEW - 1, now + trust::CLOCK_SKEW + 1] {
        let invalid = signed(&authority, &node, body.clone(), at);
        assert!(matches!(
            authority
                .usage(&invalid)
                .unwrap_err()
                .downcast::<Fault>()
                .unwrap(),
            Fault::Invalid
        ));
    }
    assert_eq!(authority.store.put_count, writes);
    authority.store.delete(&key("node", &id)).unwrap();
    save(
        &mut authority.store,
        &key("retired-node", &id),
        &NodePolicy {
            version: 2,
            admission: Admission::Disabled,
            anonymous: false,
        },
    )
    .unwrap();
    authority.store.reset_reads();
    let status = status_batch(&authority, &node, session.account, 3);
    assert!(matches!(
        reply(&mut authority, &status),
        ReportResult::Status { sync: None, .. }
    ));
    let denied_events = observability::capture_events(|| {
        assert!(
            matches!(authority.usage(&request).unwrap_err().downcast::<Fault>().unwrap(), Fault::Denied { reason } if reason == "node_unregistered")
        );
    });
    let denied = observability::events_named(&denied_events, "node_entitlement_lookup_denied");
    assert_eq!(denied.len(), 1);
    assert_eq!(denied[0]["level"], "DEBUG");
    assert_eq!(denied[0]["fields"]["requested"], 2);
    assert_eq!(denied[0]["fields"]["reason"], "node_unregistered");
    assert_eq!(
        authority.store.key_reads(&key("account", &session.account)),
        0
    );
}

#[test]
fn corrupted_priority_ms_recomputes_without_underflowing_trace_delta() {
    let mut authority = fixture();
    let account = authority
        .register("source", registration(1))
        .unwrap()
        .account;
    let node = SigningKey::from_bytes(&[14; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let now = authority.environment.now;
    let day = now / DAY_SECONDS;
    save(
        &mut authority.store,
        &format!("{}/{day}", key("usage", &account)),
        &DailyUsageRecord {
            bytes: 0,
            version: 1,
            priority_intervals: Vec::new(),
            priority_ms: 500,
        },
    )
    .unwrap();
    let request = signed(
        &authority,
        &node,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![UsageRecord {
                account,
                day,
                bytes: 0,
                priority_intervals: vec![DayIntervalMs(10, 20)],
            }],
        },
        now,
    );
    let events = observability::capture_events(|| {
        reply(&mut authority, &request);
    });
    let daily = authority.daily_usage(&account, day).unwrap();
    assert_eq!(daily.priority_ms, 10);
    assert_eq!(daily.priority_intervals, [DayIntervalMs(10, 20)]);
    let debited = observability::events_named(&events, "account_priority_debited");
    assert_eq!(debited.len(), 1);
    assert_eq!(debited[0]["fields"]["reported_ms"], 10);
    assert_eq!(debited[0]["fields"]["merged_delta_ms"], 0);
    assert_eq!(debited[0]["fields"]["total_priority_ms"], 10);
}

#[test]
fn historical_rows_keep_the_allowance_revision_when_priority_policy_changes() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let mut old = serde_json::to_value(Settings::default()).unwrap();
    old.as_object_mut()
        .unwrap()
        .remove("daily_priority_seconds");
    save(&mut authority.store, "settings", &old).unwrap();
    save(&mut authority.store, "daily-bytes-version", &17).unwrap();
    let usage: DailyUsageRecord = serde_json::from_str(r#"{"bytes":10,"version":3}"#).unwrap();
    assert!(
        serde_json::to_value(&usage)
            .unwrap()
            .get("priority_intervals_ms")
            .is_none()
    );
    let policy = authority
        .entitlement_policy(authority.environment.now)
        .unwrap();
    let before = policy.evaluate(&usage).unwrap();
    assert_eq!(
        (before.version, before.remaining_priority_seconds),
        (20, 600)
    );
    for seconds in [0, 59, DAY_SECONDS + 1] {
        assert!(
            authority
                .update_settings(
                    &admin,
                    &SettingsChanges {
                        daily_priority_seconds: Some(seconds),
                        ..Default::default()
                    }
                )
                .is_err()
        );
    }
    authority
        .update_settings(
            &admin,
            &SettingsChanges {
                daily_priority_seconds: Some(60),
                ..Default::default()
            },
        )
        .unwrap();
    let mut used = usage;
    used.charge(0, vec![DayIntervalMs(10_000, 90_000)]).unwrap();
    let after = authority
        .entitlement_policy(authority.environment.now)
        .unwrap()
        .evaluate(&used)
        .unwrap();
    assert_eq!((after.version, after.remaining_priority_seconds), (22, 0));
    assert_eq!(
        load::<u64>(&authority.store, "daily-bytes-version").unwrap(),
        Some(18)
    );
}

#[test]
fn split_priority_records_apply_once_and_retries_acknowledge_without_writes() {
    let mut authority = fixture();
    let mut accounts = [1, 2].map(|id| {
        authority
            .register("source", registration(id))
            .unwrap()
            .account
    });
    accounts.sort_unstable();
    let [a, b] = accounts;
    let [first, second] = [3, 4].map(|seed| SigningKey::from_bytes(&[seed; 32]));
    for node in [&first, &second] {
        authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    }
    let now = authority.environment.now;
    let day = now / DAY_SECONDS;
    let record = |account, day, start, end| UsageRecord {
        account,
        day,
        bytes: 0,
        priority_intervals: vec![DayIntervalMs(start, end)],
    };
    let report = |records| ReportBody::Usage {
        seq: NonZeroU64::MIN,
        records,
    };
    let request = signed(
        &authority,
        &first,
        report(vec![
            record(b, day, 0, 1_000),
            record(a, day, 0, 2_000),
            record(b, day - 1, 0, 3_000),
            record(a, day, 2_000, 3_000),
        ]),
        now,
    );
    let expected = ReportResult::UsageReceived {
        acknowledged_seq: 1,
    };
    assert_eq!(reply(&mut authority, &request), expected);
    assert_eq!(authority.daily_usage(&a, day).unwrap().priority_ms, 3_000);
    assert_eq!(authority.daily_usage(&b, day).unwrap().priority_ms, 1_000);
    assert_eq!(
        authority.daily_usage(&b, day - 1).unwrap().priority_ms,
        3_000
    );
    let other = signed(
        &authority,
        &second,
        report(vec![record(a, day, 1_000, 4_000)]),
        now,
    );
    assert_eq!(reply(&mut authority, &other), expected);
    authority.store.reset_reads();
    let writes = authority.store.put_count;
    assert_eq!(reply(&mut authority, &request), expected);
    assert_eq!(authority.store.put_count, writes);
    assert_eq!(authority.store.key_reads(&key("usage", &a)), 0);
    assert_eq!(authority.daily_usage(&a, day).unwrap().priority_ms, 4_000);
}

#[test]
fn legacy_v2_usage_domain_is_rejected_even_for_status_and_byte_only_batches() {
    let mut authority = fixture();
    let account = authority
        .register("source", registration(1))
        .unwrap()
        .account;
    let node = SigningKey::from_bytes(&[9; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let now = authority.environment.now;
    let day = now / DAY_SECONDS;
    let bodies = [
        ReportBody::Status {
            peak_5s_egress_bps: None,
            resident_accounts: vec![account],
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
        ReportBody::Usage {
            seq: NonZeroU64::MIN,
            records: vec![UsageRecord {
                account,
                day,
                bytes: 64,
                priority_intervals: Vec::new(),
            }],
        },
        ReportBody::EntitlementLookup {
            accounts: vec![account],
        },
    ];
    for body in bodies {
        let batch = Batch {
            id: [7; 16],
            node: node.verifying_key().to_bytes(),
            issuer: authority.signing.generation.issuer,
            created_at: now,
            body,
        };
        let legacy = trust::sign(
            b"windshare/node-usage/v2\0",
            &serde_json::to_vec(&batch).unwrap(),
            &node,
        );
        let fault = authority
            .usage(&legacy)
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(
            matches!(fault, Fault::Denied { ref reason } if reason == "node_signature"),
            "expected node_signature rejection, got {fault:?}"
        );
    }
    let current = status_batch(&authority, &node, account, 8);
    assert!(matches!(
        reply(&mut authority, &current),
        ReportResult::Status { .. }
    ));
}
