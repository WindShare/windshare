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
            build: None,
            load: Load {
                relay_budget,
                applied_policy_version: 0,
                resident_shares: 0,
                active_sessions: 0,
                wire_bytes: 0,
                forwarded_bytes: 0,
                admission_refusals: 0,
            },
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
        account: [4; 16],
        day: 2,
        bytes: 1024,
    };
    assert!(sample_usage(1, vec![record]).valid());
    assert!(sample_usage(MAX_USAGE_SEQ, vec![record]).valid());
    assert!(!sample_usage(MAX_USAGE_SEQ + 1, vec![record]).valid());
    assert!(!sample_usage(1, Vec::new()).valid());
    assert!(!sample_usage(1, vec![UsageRecord { day: 3, ..record }]).valid());
    assert!(!sample_usage(1, vec![UsageRecord { bytes: 0, ..record }]).valid());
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
