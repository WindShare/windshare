use super::*;
use alloc::vec;
use core::num::NonZeroU64;

fn sample_status(relay_budget: Option<MonthlyBudget>) -> Batch {
    Batch {
        id: [1; 16],
        node: [2; 32],
        issuer: [3; 32],
        created_at: crate::entitlement::DAY_SECONDS * 2,
        body: ReportBody::Status {
            resident_accounts: Vec::new(),
            peak_5s_egress_bps: None,
            build: None,
            load: Box::new(Load {
                relay_budget,
                applied_policy_version: 0,
                resident_shares: 0,
                active_sessions: 0,
                wire_bytes: 0,
                forwarded_bytes: 0,
                admission_refusals: 0,
                connections: None,
            }),
        },
    }
}

fn sample_usage(seq: u64, records: Vec<UsageRecord>) -> Batch {
    Batch {
        id: [1; 16],
        node: [2; 32],
        issuer: [3; 32],
        created_at: crate::entitlement::DAY_SECONDS * 2,
        body: ReportBody::Usage {
            seq: NonZeroU64::new(seq).unwrap(),
            records,
        },
    }
}

#[test]
fn status_distinguishes_a_missing_egress_peak_from_an_idle_window() {
    let batch = sample_status(None);
    let mut value = serde_json::to_value(&batch).unwrap();
    assert!(value["body"].get("peak_5s_egress_bps").is_none());
    value["body"]["peak_5s_egress_bps"] = 0.into();
    let idle: Batch = serde_json::from_value(value.clone()).unwrap();
    assert_ne!(idle, batch);
    assert_eq!(serde_json::to_value(idle).unwrap(), value);
    value["body"]["peak_5s_egress_bps"] = serde_json::Value::Null;
    assert!(serde_json::from_value::<Batch>(value).is_err());
}

#[test]
fn monthly_budget_validation_enforces_reset_day_and_storage_range() {
    for reset_day_utc in [
        MonthlyBudget::MIN_RESET_DAY_UTC,
        MonthlyBudget::MAX_RESET_DAY_UTC,
    ] {
        for bytes in [0, MonthlyBudget::MAX_BYTES] {
            let budget = MonthlyBudget {
                bytes,
                reset_day_utc,
            };
            assert_eq!(budget.validate(), Ok(()));
            assert!(budget.valid());
        }
    }
    for reset_day_utc in [0, MonthlyBudget::MAX_RESET_DAY_UTC + 1, u8::MAX] {
        let budget = MonthlyBudget {
            bytes: 1024,
            reset_day_utc,
        };
        assert_eq!(budget.validate(), Err(BudgetError::ResetDayOutOfRange));
        assert!(!budget.valid());
    }
    let oversized = MonthlyBudget {
        bytes: MonthlyBudget::MAX_BYTES + 1,
        reset_day_utc: 1,
    };
    assert_eq!(oversized.validate(), Err(BudgetError::BytesOutOfRange));
    assert!(!oversized.valid());
}

#[test]
fn batch_validation_checks_optional_relay_budget() {
    assert!(sample_status(None).valid());
    assert!(
        sample_status(Some(MonthlyBudget {
            bytes: MonthlyBudget::MAX_BYTES,
            reset_day_utc: MonthlyBudget::MAX_RESET_DAY_UTC,
        }))
        .valid()
    );
    assert!(
        !sample_status(Some(MonthlyBudget {
            bytes: 1024,
            reset_day_utc: 0,
        }))
        .valid()
    );
    assert!(
        !sample_status(Some(MonthlyBudget {
            bytes: MonthlyBudget::MAX_BYTES + 1,
            reset_day_utc: 15,
        }))
        .valid()
    );
}

#[test]
fn usage_batch_validation_enforces_non_empty_records_and_sequence_range() {
    let record = UsageRecord {
        priority_intervals: Vec::new(),
        account: [4; 16],
        day: 2,
        bytes: 1024,
    };
    assert!(sample_usage(1, vec![record.clone()]).valid());
    assert!(sample_usage(MAX_USAGE_SEQ, vec![record.clone()]).valid());
    assert!(!sample_usage(MAX_USAGE_SEQ + 1, vec![record.clone()]).valid());
    assert!(!sample_usage(1, Vec::new()).valid());
    assert!(
        !sample_usage(
            1,
            vec![UsageRecord {
                day: 3,
                ..record.clone()
            }]
        )
        .valid()
    );
    assert!(
        !sample_usage(
            1,
            vec![UsageRecord {
                bytes: 0,
                ..record.clone()
            }]
        )
        .valid()
    );
    assert!(
        !sample_usage(
            1,
            vec![UsageRecord {
                account: [0; 16],
                ..record
            }]
        )
        .valid()
    );
}

#[test]
fn drain_confirmation_requires_explicit_policy_and_resident_count() {
    let status = serde_json::to_value(sample_status(None)).unwrap();
    for field in ["applied_policy_version", "resident_shares"] {
        let mut incomplete = status.clone();
        incomplete["body"]["load"]
            .as_object_mut()
            .unwrap()
            .remove(field);
        assert!(
            serde_json::from_value::<Batch>(incomplete).is_err(),
            "{field}"
        );
    }
}

#[test]
fn status_batch_checks_optional_build_and_omits_absent_build_on_wire() {
    let mut batch = sample_status(None);
    let encoded_without_build = serde_json::to_string(&batch).unwrap();
    assert!(!encoded_without_build.contains("\"build\""));
    assert_eq!(
        serde_json::from_str::<Batch>(&encoded_without_build).unwrap(),
        batch
    );

    let valid_build = NodeBuild::from_parts(
        Some("v0.1.7"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();
    if let ReportBody::Status { build, .. } = &mut batch.body {
        *build = Some(valid_build.clone());
    }
    assert!(batch.valid());
    let encoded_with_build = serde_json::to_string(&batch).unwrap();
    assert_eq!(
        serde_json::from_str::<Batch>(&encoded_with_build).unwrap(),
        batch
    );

    // Persisted/replayable accounting batches cannot carry build identity on the wire.
    let mut usage_with_build = serde_json::to_value(sample_usage(
        1,
        vec![UsageRecord {
            priority_intervals: Vec::new(),
            account: [4; 16],
            day: 1,
            bytes: 64,
        }],
    ))
    .unwrap();
    usage_with_build["body"]["build"] = serde_json::to_value(&valid_build).unwrap();
    assert!(serde_json::from_value::<Batch>(usage_with_build).is_err());

    let mut invalid_dirty_release = serde_json::to_value(sample_status(None)).unwrap();
    invalid_dirty_release["body"]["build"] = serde_json::json!({
        "release": "v0.1.7",
        "commit": "0123456789abcdef0123456789abcdef01234567",
        "dirty": true,
    });
    assert!(serde_json::from_value::<Batch>(invalid_dirty_release).is_err());

    let mut invalid_short_commit = serde_json::to_value(sample_status(None)).unwrap();
    invalid_short_commit["body"]["build"] = serde_json::json!({
        "commit": "short",
    });
    assert!(serde_json::from_value::<Batch>(invalid_short_commit).is_err());
}

#[test]
fn priority_records_require_canonical_bounded_intervals_in_the_reported_day() {
    use crate::{entitlement::DAY_SECONDS, trust::CLOCK_SKEW};
    let record = |intervals| UsageRecord {
        account: [9; 16],
        day: 1,
        bytes: 0,
        priority_intervals: intervals,
    };
    let created = DAY_SECONDS + 4;
    assert!(record(vec![DayIntervalMs(0, 1), DayIntervalMs(2, 4)]).valid(created));
    let mut wire = serde_json::to_value(record(vec![DayIntervalMs(0, 150)])).unwrap();
    let intervals = wire
        .as_object_mut()
        .unwrap()
        .remove("priority_intervals_ms")
        .unwrap();
    wire["priority_intervals"] = intervals;
    assert!(serde_json::from_value::<UsageRecord>(wire).is_err());
    for intervals in [
        vec![DayIntervalMs(3, 3)],
        vec![DayIntervalMs(3, 2)],
        vec![DayIntervalMs(0, 86_400_001)],
        vec![DayIntervalMs(0, 2), DayIntervalMs(2, 4)],
        vec![DayIntervalMs(3, 4), DayIntervalMs(1, 2)],
        vec![DayIntervalMs(0, 3), DayIntervalMs(2, 4)],
    ] {
        assert!(!record(intervals).valid(created));
    }
    let skew_end = u32::try_from((4 + CLOCK_SKEW) * MILLIS_PER_SECOND).unwrap();
    assert!(record(vec![DayIntervalMs(0, skew_end)]).valid(created));
    assert!(!record(vec![DayIntervalMs(0, skew_end + 1)]).valid(created));
    let late = UsageRecord {
        day: u64::MAX / DAY_SECONDS,
        ..record(vec![DayIntervalMs(0, 86_400_000)])
    };
    assert!(!late.valid(u64::MAX));
    let many = (0..=u32::try_from(MAX_RECORD_INTERVALS).unwrap())
        .map(|i| DayIntervalMs(2 * i, 2 * i + 1))
        .collect();
    assert!(!record(many).valid(2 * DAY_SECONDS));
    assert_eq!(
        serde_json::to_string(&DayIntervalMs(0, 1)).unwrap(),
        "[0,1]"
    );
}

#[test]
fn lookup_requires_bounded_sorted_distinct_accounts() {
    let mut batch = sample_status(None);
    let ascending: Vec<AccountId> = (1..=u128::try_from(STATUS_BATCH_ENTRIES + 1).unwrap())
        .map(u128::to_be_bytes)
        .collect();
    let max_accounts = ascending[..STATUS_BATCH_ENTRIES].to_vec();
    for accounts in [
        vec![],
        vec![[0; 16]],
        vec![[2; 16], [1; 16]],
        vec![[1; 16]; 2],
        ascending,
    ] {
        batch.body = ReportBody::EntitlementLookup { accounts };
        assert!(!batch.valid());
    }
    for accounts in [vec![[1; 16], [2; 16]], max_accounts] {
        batch.body = ReportBody::EntitlementLookup { accounts };
        assert!(batch.valid());
    }
}

#[test]
fn report_result_usage_conflict_round_trips_tagged_json() {
    let conflict = ReportResult::UsageConflict {
        acknowledged_seq: 6,
    };
    let encoded = serde_json::to_string(&conflict).unwrap();
    assert_eq!(encoded, r#"{"kind":"usage_conflict","acknowledged_seq":6}"#);
    assert_eq!(
        serde_json::from_str::<ReportResult>(&encoded).unwrap(),
        conflict
    );
}

#[test]
fn disabled_nodes_can_sync_even_before_the_first_change() {
    for sync in [
        None,
        Some(SyncWatermarks {
            block_version: 0,
            revocation_seq: 0,
        }),
    ] {
        let status = ReportResult::Status {
            entitlements: alloc::vec![],
            sync,
            policy: NodePolicy {
                version: 1,
                admission: Admission::Disabled,
                anonymous: false,
            },
            acknowledged_seq: 0,
        };
        assert_eq!(
            serde_json::from_slice::<ReportResult>(&serde_json::to_vec(&status).unwrap()).unwrap(),
            status
        );
    }
}

#[test]
fn connection_load_round_trips_with_optional_public_ceiling_and_rate_refusals() {
    let pool = |limit, in_use| PoolLoad {
        in_use,
        limit,
        standard_limit: limit - limit / 8,
        anonymous_limit: limit - 2 * (limit / 8),
        refusals: 1,
    };
    let uncapped = ConnectionLoad {
        senders: pool(512, 10),
        receivers: pool(256, 4),
        controls: pool(32, 0),
        attempt_rate_refusals: Some(2),
        public: None,
    };
    let encoded = serde_json::to_string(&uncapped).unwrap();
    assert!(!encoded.contains("\"public\""));
    let mut missing = serde_json::to_value(uncapped).unwrap();
    assert_eq!(missing["attempt_rate_refusals"], 2);
    missing
        .as_object_mut()
        .unwrap()
        .remove("attempt_rate_refusals");
    let observed: ConnectionLoad = serde_json::from_value(missing.clone()).unwrap();
    assert_eq!(observed.attempt_rate_refusals, None);
    assert_eq!(serde_json::to_value(observed).unwrap(), missing);
    missing["attempt_rate_refusals"] = serde_json::Value::Null;
    assert!(serde_json::from_value::<ConnectionLoad>(missing).is_err());
    assert_eq!(
        serde_json::from_str::<ConnectionLoad>(&encoded).unwrap(),
        uncapped
    );

    let capped = ConnectionLoad {
        public: Some(PublicConnectionLoad {
            senders: 48,
            receivers: 16,
            limit: 64,
            sender_limit: 48,
            refusals: 5,
        }),
        ..uncapped
    };
    let encoded_capped = serde_json::to_string(&capped).unwrap();
    assert_eq!(
        serde_json::from_str::<ConnectionLoad>(&encoded_capped).unwrap(),
        capped
    );
}
