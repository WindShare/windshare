use super::*;
use crate::usage::daily::{initialize, report};
use windshare_relay_access::usage::DayIntervalMs;

#[test]
fn daily_usage_counts_only_first_positive_charge_across_nodes_and_restarts() {
    let mut authority = fixture();
    let now = 12 * DAY_SECONDS + 60;
    authority.environment.now = now;
    let today = now / DAY_SECONDS;
    let yesterday = today - 1;
    let a = authority.register("a", registration(1)).unwrap().account;
    let b = authority.register("b", registration(2)).unwrap().account;
    let [east, west] = [5, 6].map(|seed| SigningKey::from_bytes(&[seed; 32]));
    for node in [&east, &west] {
        authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    }
    initialize(&mut authority.store, now).unwrap();
    let record = |account, day, bytes| UsageRecord {
        account,
        day,
        bytes,
        priority_intervals: vec![DayIntervalMs(0, 10_000)],
    };
    let batch = Batch {
        id: [9; 16],
        node: east.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: now,
        body: ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![
                record(a, today, 7),
                record(a, today, 8),
                record(b, today, u64::MAX),
                record(a, yesterday, 0),
                record(b, yesterday, 23),
            ],
        },
    };
    let signed = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), &east);
    let before = authority.store.put_count;
    reply(&mut authority, &signed);
    reply(&mut authority, &signed);
    // Four account-days, one cursor and one projection even across midnight.
    assert_eq!(authority.store.put_count - before, 6);
    let usage = authority.daily_usage(&a, today).unwrap();
    assert_eq!((usage.bytes, usage.priority_seconds()), (15, 10));
    authority.store.reset_reads();
    let days = report(&authority.store, now).unwrap();
    assert_eq!(
        authority.store.read_counts.borrow().values().sum::<usize>(),
        1
    );
    assert_eq!(days.len(), 7);
    assert_eq!((days[0].day, days[0].accounts), (today, 2));
    assert_eq!(days[0].bytes, (u128::from(u64::MAX) + 15).to_string());
    assert_eq!((days[1].day, days[1].accounts), (yesterday, 1));
    assert_eq!(days[1].bytes, "23");
    assert!(days[2..].iter().all(|d| d.accounts == 0 && d.bytes == "0"));

    let mut authority =
        Authority::new(authority.store, authority.environment, signing_fixture(1)).unwrap();
    initialize(&mut authority.store, now).unwrap();
    let repeated = usage_batch(&authority, &west, a, 1, 1, today, 5);
    reply(&mut authority, &repeated);
    let delayed = usage_batch(&authority, &west, a, 2, 2, yesterday, 9);
    reply(&mut authority, &delayed);
    let days = report(&authority.store, now).unwrap();
    assert_eq!(days[0].accounts, 2);
    assert_eq!(days[0].bytes, (u128::from(u64::MAX) + 20).to_string());
    assert_eq!(days[1].accounts, 2);
    assert_eq!(days[1].bytes, "32");
}

#[test]
fn reporting_window_follows_authority_time_without_discarding_skewed_charges() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[7; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let account = authority.register("a", registration(1)).unwrap().account;
    let midnight = 10 * DAY_SECONDS;
    authority.environment.now = midnight;
    let early = usage_batch(&authority, &node, account, 1, 1, 10, 42);
    authority.environment.now -= 1;
    reply(&mut authority, &early);
    let oldest = usage_batch(&authority, &node, account, 2, 2, 3, 13);
    reply(&mut authority, &oldest);
    let before = authority.store.put_count;
    let delayed = usage_batch(&authority, &node, account, 3, 3, 2, 19);
    reply(&mut authority, &delayed);
    assert_eq!(authority.daily_usage_bytes(&account, 2).unwrap(), 19);
    assert_eq!(authority.store.put_count - before, 3);
    let history = crate::usage::daily::history(&authority.store, midnight).unwrap();
    assert_eq!(history.iter().find(|row| row.day == 2).unwrap().bytes, "19");
    let days = report(&authority.store, midnight - 1).unwrap();
    assert_eq!((days[0].day, days[6].day), (9, 3));
    assert_eq!(days[6].bytes, "13");
    let days = report(&authority.store, midnight).unwrap();
    assert_eq!((days[0].day, days[6].day), (10, 4));
    assert_eq!(days[0].bytes, "42");
    assert!(
        report(&authority.store, midnight + 7 * DAY_SECONDS)
            .unwrap()
            .iter()
            .all(|d| d.accounts == 0)
    );
    assert_eq!(authority.store.put_count - before, 3);
}

#[test]
fn longer_history_does_not_backfill_pruned_days_as_zero() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[7; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let account = authority.register("a", registration(1)).unwrap().account;
    authority
        .store
        .put("relay-usage/daily", r#"{"complete_from":0,"days":{}}"#)
        .unwrap();
    let now = 20 * DAY_SECONDS;
    authority.environment.now = now;
    initialize(&mut authority.store, now).unwrap();
    let days = crate::usage::daily::history(&authority.store, now).unwrap();
    assert_eq!(days.len(), 7);
    let batch = usage_batch(&authority, &node, account, 1, 1, 20, 1);
    reply(&mut authority, &batch);
    let store = authority.store;
    let days = crate::usage::daily::history(&store, now + DAY_SECONDS).unwrap();
    assert_eq!(days.len(), 8);
    assert_eq!(days[1].bytes, "1");
    assert_eq!(
        crate::usage::daily::history(&store, now + 30 * DAY_SECONDS)
            .unwrap()
            .len(),
        30
    );
}

#[test]
fn existing_ledger_without_a_window_does_not_claim_known_zeros() {
    let mut store = Memory::default();
    store.put("usage-cursor/node", "{}").unwrap();
    let now = 10 * DAY_SECONDS;
    initialize(&mut store, now).unwrap();
    assert!(report(&store, now).unwrap().is_empty());
    let days = report(&store, now + DAY_SECONDS).unwrap();
    assert_eq!(days.len(), 1);
    assert_eq!((days[0].day, days[0].accounts), (11, 0));
}

#[test]
fn broken_daily_totals_cannot_reject_a_charge_or_erase_other_days() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[8; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let account = authority.register("a", registration(1)).unwrap().account;
    let day = 12;
    authority.environment.now = day * DAY_SECONDS;
    let raw = format!(
        r#"{{"complete_from":0,"days":{{"11":{{"bytes":7,"accounts":1}},"12":{{"bytes":{},"accounts":1}}}}}}"#,
        u128::MAX
    );
    authority.store.put("relay-usage/daily", &raw).unwrap();
    for seq in 1..=2 {
        let charge = usage_batch(&authority, &node, account, seq, u64::from(seq), day, 9);
        reply(&mut authority, &charge);
    }
    assert_eq!(authority.daily_usage_bytes(&account, day).unwrap(), 18);
    let days = report(&authority.store, authority.environment.now).unwrap();
    assert!(!days.iter().any(|row| row.day == day));
    assert_eq!(days[0].bytes, "7");
}

#[test]
fn a_damaged_summary_does_not_block_charges_or_publish_partial_totals() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[8; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "relay");
    let account = authority.register("a", registration(1)).unwrap().account;
    let now = authority.environment.now;
    let day = now / DAY_SECONDS;
    authority.store.put("relay-usage/daily", "invalid").unwrap();
    assert!(report(&authority.store, now).is_err());

    let charge = usage_batch(&authority, &node, account, 1, 1, day, 25);
    reply(&mut authority, &charge);
    assert_eq!(authority.daily_usage_bytes(&account, day).unwrap(), 25);
    assert!(report(&authority.store, now).unwrap().is_empty());

    let before = authority.store.put_count;
    let later = usage_batch(&authority, &node, account, 2, 2, day, 15);
    reply(&mut authority, &later);
    assert_eq!(authority.store.put_count - before, 2);
    authority.environment.now += DAY_SECONDS;
    let next = usage_batch(&authority, &node, account, 3, 3, day + 1, 9);
    reply(&mut authority, &next);
    let days = report(&authority.store, authority.environment.now).unwrap();
    assert_eq!(days.len(), 1);
    assert_eq!(days[0].bytes, "9");
    assert_eq!(days[0].accounts, 1);
}
