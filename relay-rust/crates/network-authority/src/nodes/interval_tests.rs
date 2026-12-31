use super::*;
use serde_json::{Value, json};

fn record_sample(auth: &mut Authority<Memory, Clock>, signed: &[u8]) -> RelaySample {
    auth.usage(signed).unwrap().relay.unwrap().sample().unwrap()
}

fn draining_relay() -> (Authority<Memory, Clock>, String, SigningKey) {
    let mut auth = fixture();
    let admin = auth
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[42; 32]);
    let id = node.verifying_key().to_bytes();
    save(&mut auth.store, &key("node", &id), &draining_node(id)).unwrap();
    let load = Load {
        active_sessions: 2,
        wire_bytes: 500,
        admission_refusals: 9,
        ..status_load(2, 1)
    };
    let signed = sign_load(&auth, &node, 1, auth.environment.now, load, None);
    let _ = status(&mut auth, &signed);
    (auth, admin, node)
}

#[test]
fn status_peaks_are_signed_once_and_do_not_change_the_counter_baseline() {
    let (mut auth, _, node) = draining_relay();
    for (id, peak, expected) in [(2, 800, Some(800)), (3, 900, None), (4, 0, Some(0))] {
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let batch = Batch {
            id: [id; 16],
            node: node.verifying_key().to_bytes(),
            issuer: auth.signing.generation.issuer,
            created_at: auth.environment.now,
            body: ReportBody::Status {
                resident_accounts: vec![],
                build: None,
                peak_5s_egress_bps: Some(peak),
                load: Box::new(Load {
                    wire_bytes: 500 + u64::from(id),
                    admission_refusals: 9,
                    ..status_load(2, 1)
                }),
            },
        };
        let signed = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), &node);
        let sample = record_sample(&mut auth, &signed);
        assert_eq!(sample.peak_5s_egress_bps, expected);
        assert_eq!(
            sample.interval.unwrap().egress_bytes,
            if id == 2 { 2 } else { 1 }
        );
        assert!(matches!(
            auth.usage(&signed).unwrap().relay,
            Some(crate::RelayReceipt::Liveness { .. })
        ));
    }
}

#[test]
fn only_live_relay_status_produces_a_sample_without_extra_storage() {
    let mut auth = fixture();
    let node = SigningKey::from_bytes(&[42; 32]);
    let id = node.verifying_key().to_bytes();
    for (state, role, expected) in [
        (NodeState::Disabled, Role::Relay, false),
        (NodeState::Active, Role::Stun, false),
        (NodeState::Active, Role::Relay, true),
        (NodeState::Canary, Role::Relay, true),
        (NodeState::Draining, Role::Relay, true),
    ] {
        let mut enrolled = node_in_state(id, state);
        enrolled.spec.roles = vec![role];
        let record = key("node", &id);
        save(&mut auth.store, &record, &enrolled).unwrap();
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let signed = sign_status(&auth, &node, 1, auth.environment.now, 2, 0);
        auth.store.reset_reads();
        let writes = auth.store.put_count;
        let receipt = auth.usage(&signed).unwrap().relay;
        assert_eq!(receipt.is_some(), expected);
        assert_eq!(
            receipt.and_then(crate::RelayReceipt::sample).is_some(),
            expected
        );
        // Enrollment, accounting cursor, block and revocation watermarks, load.
        assert_eq!(auth.store.read_counts.borrow().values().sum::<usize>(), 5);
        assert_eq!(auth.store.key_reads(&record), 1);
        assert_eq!(auth.store.key_reads(&key("node-load", &id)), 1);
        assert_eq!(auth.store.put_count, writes + 1);
    }
    auth.store.delete(&key("node", &id)).unwrap();
    save(
        &mut auth.store,
        &key("retired-node", &id),
        &draining_node(id).policy(),
    )
    .unwrap();
    let signed = sign_status(&auth, &node, 2, auth.environment.now, 2, 0);
    assert!(auth.usage(&signed).unwrap().relay.is_none());
}

fn corrupt_interval() -> Value {
    json!({
        "seconds": REPORT_INTERVAL_SECONDS,
        "average_egress_bps": "corrupt",
        "admission_refusals": 3,
    })
}

#[test]
fn full_pool_samples_require_observed_occupancy_at_a_hard_limit() {
    let (mut auth, _, node) = draining_relay();
    let mut pools = pool_snapshot();
    let mut sample = |connections: Option<ConnectionLoad>| {
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let load = Load {
            connections: connections.map(Box::new),
            ..status_load(2, 0)
        };
        let signed = sign_load(&auth, &node, 2, auth.environment.now, load, None);
        record_sample(&mut auth, &signed).pool_full
    };
    assert_eq!(sample(None), None);
    assert_eq!(sample(Some(pools)), Some(true));
    pools.public = None;
    pools.senders.refusals += 10;
    assert_eq!(sample(Some(pools)), Some(false));
    pools.controls.in_use = pools.controls.limit;
    assert_eq!(sample(Some(pools)), Some(true));
}

#[test]
fn committed_samples_keep_exact_bytes_and_the_capacity_at_receipt() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let mut enrolled = draining_node(id);
    let mut samples = Vec::new();
    // One and seven bytes both display as 1 bps over a minute.
    for (step, capacity, bytes) in [(2, 100, 501), (3, 200, 508), (4, 200, 508)] {
        enrolled.spec.capacity_mbps = capacity;
        save(&mut auth.store, &key("node", &id), &enrolled).unwrap();
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let now = auth.environment.now;
        let load = Load {
            wire_bytes: bytes,
            admission_refusals: 9,
            active_sessions: 3,
            ..status_load(2, 12)
        };
        let signed = sign_load(&auth, &node, step, now, load, None);
        let sample = record_sample(&mut auth, &signed);
        assert_eq!((sample.created_at, sample.reported_at), (now, now));
        assert_eq!((sample.active_sessions, sample.resident_shares), (3, 12));
        let report = auth.node_by_key(&admin, &id).unwrap().report.unwrap();
        let interval = sample.interval.unwrap();
        assert_eq!(
            report.interval.unwrap().average_egress_bps,
            interval.average_egress_bps()
        );
        samples.push((
            sample.capacity_mbps,
            interval.egress_bytes,
            interval.average_egress_bps(),
        ));
    }
    assert_eq!(samples, [(100, 1, 1), (200, 7, 1), (200, 0, 0)]);
}

#[test]
fn out_of_order_status_updates_drain_but_cannot_replay_an_interval_after_eviction() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let start = auth.environment.now;
    let record = key("node-load", &id);
    let mut totals = (0, 0);
    // At +140 the immediate predecessor would give a plausible 60-second
    // delta, but part of it has already been counted at +60.
    for (step, sent, received, expected) in [
        (2, 60, 60, Some(Some(60))),
        (3, 60, 61, None),
        (4, 20, 80, None),
        (5, 80, 140, Some(None)),
        (6, 140, 200, Some(Some(60))),
        // A backward step on the authority clock must not manufacture an
        // interval using the clamped receipt time as a real measurement.
        (7, 200, 199, None),
        (8, 260, 260, Some(None)),
        (9, 320, 320, Some(Some(60))),
    ] {
        auth = Authority::new(auth.store, auth.environment, auth.signing).unwrap();
        auth.environment.now = start + received;
        let load = Load {
            active_sessions: u64::from(step),
            wire_bytes: 500 + sent,
            admission_refusals: 9 + sent,
            ..status_load(2, u64::from(step != 4))
        };
        let signed = sign_load(&auth, &node, step, start + sent, load, None);
        auth.store.reset_reads();
        let writes = auth.store.put_count;
        let status = auth.usage(&signed).unwrap().relay.unwrap();
        let sample = status.sample();
        assert_eq!(auth.store.key_reads(&record), 1);
        assert_eq!(auth.store.put_count, writes + 1);
        assert_eq!(sample.map(|s| s.interval.map(|i| i.egress_bytes)), expected);
        if let Some(interval) = sample.and_then(|s| s.interval) {
            totals.0 += interval.egress_bytes;
            totals.1 += interval.admission_refusals;
        }
        let detail = auth.node_by_key(&admin, &id).unwrap();
        assert_eq!(detail.cutoff_ready, step == 4);
        let report = detail.report.unwrap();
        assert_eq!(report.heartbeat.created_at, start + sent);
        let receipt = if step == 7 { 200 } else { received };
        assert_eq!(status.identity(), (id, start + receipt));
        assert_eq!(report.heartbeat.reported_at, start + receipt);
        assert_eq!(
            report.interval,
            sample.and_then(|s| s.interval).map(IntervalReport::from)
        );
        assert!(json!(report).get("sampled_through").is_none());
    }
    assert_eq!(totals, (180, 180));
}

#[test]
fn retry_does_not_erase_a_comparable_baseline_or_emit_another_snapshot() {
    let (mut auth, _, node) = draining_relay();
    auth.environment.now += REPORT_INTERVAL_SECONDS;
    let at = auth.environment.now;
    let signed = sign_load(
        &auth,
        &node,
        2,
        at,
        Load {
            wire_bytes: 503,
            admission_refusals: 11,
            ..status_load(2, 0)
        },
        None,
    );
    let first = record_sample(&mut auth, &signed);
    assert_eq!(first.interval.unwrap().egress_bytes, 3);
    auth.environment.now += 1;
    assert!(matches!(
        auth.usage(&signed).unwrap().relay,
        Some(crate::RelayReceipt::Liveness { .. })
    ));
    auth.environment.now = at + REPORT_INTERVAL_SECONDS;
    let signed = sign_load(
        &auth,
        &node,
        3,
        auth.environment.now,
        Load {
            wire_bytes: 504,
            admission_refusals: 12,
            ..status_load(2, 0)
        },
        None,
    );
    let next = record_sample(&mut auth, &signed).interval.unwrap();
    assert_eq!((next.egress_bytes, next.admission_refusals), (1, 1));
}

#[test]
fn bad_monitoring_boundaries_neither_block_drain_nor_silence_future_samples() {
    for corrupt in [json!("invalid"), json!(u64::MAX)] {
        let (mut auth, admin, node) = draining_relay();
        let id = node.verifying_key().to_bytes();
        let record = key("node-load", &id);
        let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
        row["sampled_through"] = corrupt;
        save(&mut auth.store, &record, &row).unwrap();
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let signed = sign_status(&auth, &node, 2, auth.environment.now, 2, 0);
        auth.store.reset_reads();
        assert!(matches!(
            auth.usage(&signed).unwrap().relay,
            Some(crate::RelayReceipt::Liveness { .. })
        ));
        assert_eq!(auth.store.key_reads(&record), 1);
        assert!(auth.node_by_key(&admin, &id).unwrap().cutoff_ready);
        auth.environment.now += trust::CLOCK_SKEW;
        let signed = sign_status(&auth, &node, 3, auth.environment.now, 2, 0);
        assert_eq!(record_sample(&mut auth, &signed).interval, None);
        auth.environment.now += REPORT_INTERVAL_SECONDS;
        let signed = sign_status(&auth, &node, 4, auth.environment.now, 2, 0);
        let sample = record_sample(&mut auth, &signed);
        assert_eq!(sample.interval.unwrap().egress_bytes, 0);
    }
}

#[test]
fn connection_deltas_survive_storage_independently_of_the_admission_total() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let first = auth.node_by_key(&admin, &id).unwrap().report.unwrap();
    assert_eq!(first.interval, None);
    auth.environment.now += REPORT_INTERVAL_SECONDS;
    let mut load = first.heartbeat.load;
    let pools = load.connections.as_mut().unwrap();
    pools.senders.refusals += 5;
    pools.receivers.refusals += 4;
    pools.controls.refusals += 3;
    *pools.attempt_rate_refusals.as_mut().unwrap() += 2;
    pools.public.as_mut().unwrap().refusals += 1;
    let signed = sign_load(&auth, &node, 2, auth.environment.now, load, None);
    auth.store.reset_reads();
    let writes = auth.store.put_count;
    let _ = status(&mut auth, &signed);
    assert_eq!(auth.store.key_reads(&record), 1);
    assert_eq!(auth.store.put_count, writes + 1);

    let detail = auth.node_by_key(&admin, &id).unwrap().report.unwrap();
    let page = auth.nodes(&admin, None).unwrap();
    assert_eq!(page.entries[0].report.as_ref(), Some(&detail));
    assert_eq!(
        json!(detail.interval),
        json!({
            "seconds": REPORT_INTERVAL_SECONDS,
            "average_egress_bps": 0,
            "admission_refusals": 0,
            "connection_refusals": {
                "senders": 5, "receivers": 4, "controls": 3, "attempt_rate": 2, "public": 1,
            },
        }),
    );
}

fn adjacent(
    previous: Option<ConnectionLoad>,
    current: Option<ConnectionLoad>,
) -> Option<LoadInterval> {
    let heartbeat = |time, pools: Option<ConnectionLoad>| NodeHeartbeat {
        created_at: time,
        reported_at: time,
        build: None,
        load: Load {
            connections: pools.map(Box::new),
            wire_bytes: time,
            admission_refusals: time,
            ..status_load(2, 0)
        },
    };
    heartbeat(0, previous).interval_until(&heartbeat(REPORT_INTERVAL_SECONDS, current))
}

#[test]
fn missing_snapshots_and_optional_counters_never_supply_zero_baselines() {
    let full = pool_snapshot();
    let partial = ConnectionLoad {
        public: None,
        attempt_rate_refusals: None,
        ..full
    };
    for (before, after) in [(None, Some(full)), (Some(full), None), (None, None)] {
        let interval = adjacent(before, after).unwrap();
        assert_eq!(interval.admission_refusals, REPORT_INTERVAL_SECONDS);
        assert_eq!(interval.average_egress_bps(), 8);
        assert_eq!(interval.connection_refusals, None);
    }
    for (before, after) in [(partial, full), (full, partial), (partial, partial)] {
        let interval = adjacent(Some(before), Some(after)).unwrap();
        assert_eq!(
            json!(interval.connection_refusals),
            json!({ "senders": 0, "receivers": 0, "controls": 0 })
        );
    }
}

#[test]
fn a_single_listener_reset_reveals_a_restart_even_if_totals_grew() {
    let full = pool_snapshot();
    let mut resets = [full; 5];
    resets[0].senders.refusals = 0;
    resets[1].receivers.refusals = 0;
    resets[2].controls.refusals = 0;
    resets[3].public.as_mut().unwrap().refusals = 0;
    resets[4].attempt_rate_refusals = Some(0);
    for reset in resets {
        assert_eq!(adjacent(Some(full), Some(reset)), None, "{reset:?}");
        assert_eq!(
            adjacent(Some(reset), Some(reset))
                .unwrap()
                .connection_refusals,
            Some(UNCHANGED_REFUSALS),
        );
    }
}

#[test]
fn damaged_interval_is_local_to_one_node_and_never_written_back_by_console_reads() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
    // The stored row also carries internal monitoring data. Only the public
    // heartbeat should survive discarding a malformed interval.
    let intact = json!(serde_json::from_value::<NodeHeartbeat>(row.clone()).unwrap());
    row["interval"] = corrupt_interval();
    save(&mut auth.store, &record, &row).unwrap();

    let other = [7; 32];
    save(&mut auth.store, &key("node", &other), &draining_node(other)).unwrap();
    let mut healthy = intact.clone();
    healthy["interval"] = json!({
        "seconds": REPORT_INTERVAL_SECONDS,
        "average_egress_bps": 0,
        "admission_refusals": 0,
    });
    save(&mut auth.store, &key("node-load", &other), &healthy).unwrap();

    let writes = auth.store.put_count;
    let events = observability::capture_events(|| {
        let snapshot = auth.console(&admin).unwrap();
        let entries = snapshot["node_page"]["entries"].as_array().unwrap();
        assert_eq!(entries.len(), 2);
        let report = |key| &entries.iter().find(|n| n["key"] == key).unwrap()["report"];
        assert_eq!(report(json!(id)), &intact);
        assert_eq!(report(json!(other)), &healthy);
    });
    let warnings = observability::events_named(&events, "node_load_interval_discarded");
    assert_eq!(warnings.len(), 1);
    assert_eq!(
        warnings[0]["fields"]["node_key"],
        URL_SAFE_NO_PAD.encode(id)
    );
    assert_eq!(warnings[0]["fields"]["reported_at"], auth.environment.now);

    let detail = auth.node_by_key(&admin, &id).unwrap();
    assert!(!detail.cutoff_ready);
    assert!(!detail.report_stale);
    assert_eq!(serde_json::to_value(&detail.report).unwrap(), intact);
    let page = auth.nodes(&admin, None).unwrap();
    let damaged = page.entries.iter().find(|n| n.node.key == id).unwrap();
    assert_eq!(damaged.report, detail.report);
    assert_eq!(auth.store.put_count, writes);
}

#[test]
fn legacy_pool_limits_survive_rollout_and_rewrite_on_the_next_status() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
    let pools = &mut row["load"]["connections"];
    for name in ["senders", "receivers", "controls"] {
        let fields = pools[name].as_object_mut().unwrap();
        let limit = fields.remove("standard_limit").unwrap();
        fields.insert("authenticated_limit".into(), limit);
    }
    save(&mut auth.store, &record, &row).unwrap();

    let detail = auth.node_by_key(&admin, &id).unwrap();
    let previous = detail.report.unwrap().heartbeat;
    assert_eq!(previous.load.connections.as_deref(), Some(&pool_snapshot()));

    // The authority upgrades first, so the next signed report can still use the old name.
    auth.environment.now += REPORT_INTERVAL_SECONDS;
    let batch_id = [2_u8; 16];
    let batch = json!({
        "id": batch_id,
        "node": id,
        "issuer": auth.signing.generation.issuer,
        "created_at": auth.environment.now,
        "body": { "kind": "status", "resident_accounts": [], "load": row["load"] }
    });
    let signed = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), &node);
    let sample = record_sample(&mut auth, &signed);
    assert_eq!(
        sample.interval.unwrap().seconds.get(),
        REPORT_INTERVAL_SECONDS
    );
    let updated: Value = load(&auth.store, &record).unwrap().unwrap();
    assert_eq!(updated["load"]["connections"], json!(pool_snapshot()));
}

#[test]
fn signed_status_replaces_a_broken_interval_from_raw_counters_with_one_read_and_write() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
    row["interval"] = corrupt_interval();
    save(&mut auth.store, &record, &row).unwrap();

    auth.environment.now += REPORT_INTERVAL_SECONDS;
    let load = Load {
        wire_bytes: 500 + 100 * REPORT_INTERVAL_SECONDS,
        admission_refusals: 11,
        ..status_load(2, 0)
    };
    let signed = sign_load(&auth, &node, 2, auth.environment.now, load, None);
    auth.store.reset_reads();
    let writes = auth.store.put_count;
    let sample = record_sample(&mut auth, &signed);
    assert_eq!(sample.node, id);
    assert_eq!(sample.reported_at, auth.environment.now);
    assert_eq!(auth.store.key_reads(&record), 1);
    assert_eq!(auth.store.put_count, writes + 1);
    let detail = auth.node_by_key(&admin, &id).unwrap();
    assert!(detail.cutoff_ready);
    assert_eq!(
        sample.interval.map(IntervalReport::from),
        detail.report.as_ref().unwrap().interval
    );
    assert_eq!(
        detail.report.unwrap().interval,
        Some(IntervalReport {
            seconds: NonZeroU64::new(REPORT_INTERVAL_SECONDS).unwrap(),
            average_egress_bps: 800,
            admission_refusals: 2,
            connection_refusals: Some(UNCHANGED_REFUSALS),
        })
    );
}

#[test]
fn impossible_intervals_do_not_create_false_traffic_or_refusal_alerts() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
    for (seconds, bps, refusals) in [(0, 0, 0), (60, 68, 0), (60, 0, 10)] {
        row["interval"] = json!({
            "seconds": seconds,
            "average_egress_bps": bps,
            "admission_refusals": refusals,
        });
        save(&mut auth.store, &record, &row).unwrap();
        let detail = auth.node_by_key(&admin, &id).unwrap();
        assert_eq!(detail.report.unwrap().interval, None);
    }
    let valid = adjacent(Some(pool_snapshot()), Some(pool_snapshot())).unwrap();
    row["interval"] = json!(IntervalReport {
        average_egress_bps: 0,
        admission_refusals: 0,
        ..IntervalReport::from(valid)
    });
    for kind in ["senders", "receivers", "controls", "public", "attempt_rate"] {
        let mut invalid = row.clone();
        invalid["interval"]["connection_refusals"][kind] = json!(u64::MAX);
        save(&mut auth.store, &record, &invalid).unwrap();
        let detail = auth.node_by_key(&admin, &id).unwrap();
        assert_eq!(detail.report.unwrap().interval, None, "{kind}");
    }
}

#[test]
fn invalid_heartbeat_data_is_never_recovered_as_a_missing_interval() {
    let (mut auth, admin, node) = draining_relay();
    let id = node.verifying_key().to_bytes();
    let record = key("node-load", &id);
    let mut row: Value = load(&auth.store, &record).unwrap().unwrap();
    row["interval"] = corrupt_interval();
    let signed = sign_status(&auth, &node, 2, auth.environment.now, 2, 0);
    for path in [
        "/load/applied_policy_version",
        "/load/resident_shares",
        "/reported_at",
        "/created_at",
    ] {
        let mut invalid = row.clone();
        *invalid.pointer_mut(path).unwrap() = json!("invalid");
        save(&mut auth.store, &record, &invalid).unwrap();
        let writes = auth.store.put_count;
        assert!(auth.console(&admin).is_err(), "{path}");
        assert!(auth.nodes(&admin, None).is_err(), "{path}");
        assert!(auth.node_by_key(&admin, &id).is_err(), "{path}");
        assert!(auth.usage(&signed).is_err(), "{path}");
        assert_eq!(auth.store.put_count, writes);
    }
}
