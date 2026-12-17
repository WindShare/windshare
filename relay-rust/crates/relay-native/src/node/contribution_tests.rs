use super::*;

#[test]
fn default_daily_budget_derives_from_monthly_budget_or_falls_back_to_20_gib() {
    assert_eq!(default_daily_bytes(None), 20 * 1024 * 1024 * 1024);
    assert_eq!(
        default_daily_bytes(Some(MonthlyBudget {
            bytes: 1_000_000_000_000,
            reset_day_utc: 1,
        })),
        1_000_000_000_000 / 60
    );
    assert_eq!(
        default_daily_bytes(Some(MonthlyBudget {
            bytes: 3_000 * 1024 * 1024 * 1024,
            reset_day_utc: 15,
        })),
        50 * 1024 * 1024 * 1024
    );
}

#[test]
fn default_policy_is_enabled_with_automatic_daily_budget_and_unlimited_bandwidth() {
    let policy = Policy::default();
    assert!(policy.enabled);
    assert_eq!(policy.daily_bytes, None);
    assert_eq!(policy.bytes_per_second, None);
    assert_eq!(policy.connections, DEFAULT_PUBLIC_CONNECTIONS);
    assert_eq!(policy.host_uplink, None);
    policy.validate().unwrap();

    let mut unbudgeted = Settings::default();
    policy.apply_to(&mut unbudgeted);
    assert!(unbudgeted.access.contributing);
    assert_eq!(
        unbudgeted.contribution.daily_bytes,
        Some(20 * 1024 * 1024 * 1024)
    );
    assert_eq!(unbudgeted.contribution.bytes_per_second, None);
    assert_eq!(unbudgeted.access.public_connections, 64);

    let mut budgeted = Settings {
        relay_budget: Some(MonthlyBudget {
            bytes: 600 * 1024 * 1024 * 1024,
            reset_day_utc: 1,
        }),
        ..Settings::default()
    };
    policy.apply_to(&mut budgeted);
    assert_eq!(
        budgeted.contribution.daily_bytes,
        Some(10 * 1024 * 1024 * 1024)
    );
    assert_eq!(budgeted.contribution.bytes_per_second, None);

    let mut capped = Settings {
        relay_budget: Some(MonthlyBudget {
            bytes: 6_000 * 1024 * 1024 * 1024,
            reset_day_utc: 1,
        }),
        ceiling: Ceiling {
            daily_bytes: Some(5 * 1024 * 1024 * 1024),
            bytes_per_second: Some(12_500_000),
            connections: Some(16),
        },
        ..Settings::default()
    };
    policy.apply_to(&mut capped);
    assert_eq!(
        capped.contribution.daily_bytes,
        Some(5 * 1024 * 1024 * 1024)
    );
    assert_eq!(capped.contribution.bytes_per_second, Some(12_500_000));
    assert_eq!(capped.access.public_connections, 16);
}

#[test]
fn policy_validation_accepts_optional_limits_and_rejects_zero_rates_or_overflows() {
    for valid in [
        Policy::default(),
        Policy {
            daily_bytes: Some(0),
            bytes_per_second: None,
            connections: MIN_PUBLIC_CONNECTIONS,
            host_uplink: None,
            ..Policy::default()
        },
        Policy {
            daily_bytes: Some(i64::MAX as u64),
            bytes_per_second: Some(1),
            connections: 64,
            host_uplink: Some(1),
            ..Policy::default()
        },
    ] {
        valid.validate().unwrap();
    }

    for invalid in [
        Policy {
            daily_bytes: Some(u64::MAX),
            ..Policy::default()
        },
        Policy {
            bytes_per_second: Some(0),
            ..Policy::default()
        },
        Policy {
            connections: 0,
            ..Policy::default()
        },
        Policy {
            connections: 1,
            ..Policy::default()
        },
        Policy {
            host_uplink: Some(0),
            ..Policy::default()
        },
    ] {
        assert!(invalid.validate().is_err(), "{invalid:?}");
    }
}

#[test]
fn policy_changes_merge_omitted_fields_clear_nulls_and_reject_invalid_patches() {
    let base = Policy {
        enabled: true,
        daily_bytes: Some(i64::MAX as u64),
        bytes_per_second: Some(u64::MAX),
        connections: 32,
        host_uplink: Some(25_000_000),
    };

    let toggle_off: PolicyChanges = serde_json::from_value(serde_json::json!({
        "enabled": false,
    }))
    .unwrap();
    toggle_off.validate().unwrap();
    assert_eq!(
        toggle_off.apply_to(base),
        Policy {
            enabled: false,
            ..base
        }
    );

    let clear_optional: PolicyChanges = serde_json::from_value(serde_json::json!({
        "daily_bytes": null,
        "bytes_per_second": null,
        "host_uplink": null,
    }))
    .unwrap();
    clear_optional.validate().unwrap();
    assert_eq!(
        clear_optional.apply_to(base),
        Policy {
            daily_bytes: None,
            bytes_per_second: None,
            host_uplink: None,
            ..base
        }
    );

    for malformed in [
        serde_json::json!({"enabled": null}),
        serde_json::json!({"connections": null}),
        serde_json::json!({"extra": 1}),
    ] {
        assert!(
            serde_json::from_value::<PolicyChanges>(malformed.clone()).is_err(),
            "{malformed}"
        );
    }

    for invalid in [
        serde_json::json!({"daily_bytes": u64::MAX}),
        serde_json::json!({"bytes_per_second": 0}),
        serde_json::json!({"connections": 0}),
        serde_json::json!({"host_uplink": 0}),
    ] {
        let patch: PolicyChanges = serde_json::from_value(invalid.clone()).unwrap();
        assert!(patch.validate().is_err(), "{invalid}");
    }
}
