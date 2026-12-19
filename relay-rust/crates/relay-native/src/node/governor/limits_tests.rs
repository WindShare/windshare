use super::*;
use crate::node::access::{Quota, QuotaBalance};

const ISSUER: Issuer = [7; 32];
const ACCOUNT: AccountId = [1; 16];

fn policy(day: u64, version: u64, seconds: u64) -> SchedulingPolicy {
    SchedulingPolicy::Account {
        issuer: ISSUER,
        account: ACCOUNT,
        quota: Some(Quota {
            day,
            version,
            valid_until: day * DAY_SECONDS + 300,
            balance: Some(QuotaBalance {
                remaining_bytes: 1_000_000 - version,
                remaining_priority_seconds: seconds,
            }),
        }),
    }
}

fn record(start: u32, end: u32) -> UsageRecord {
    UsageRecord {
        account: ACCOUNT,
        day: 0,
        bytes: 0,
        priority_intervals: vec![windshare_relay_access::usage::DayIntervalMs(start, end)],
    }
}

fn debit(limits: &mut Limits, start_ms: u64, end_ms: u64) {
    limits.debit(
        PrioritySpan {
            account: ACCOUNT,
            start_ms,
            end_ms,
        },
        &mut Vec::new(),
    );
}

#[test]
fn only_a_covering_balance_releases_the_dispatched_slot_once() {
    let mut limits = Limits::default();
    limits.bind(ISSUER);
    assert_eq!(limits.classify(policy(0, 1, 2), 0).0, Class::Priority);
    debit(&mut limits, 0, 1_000);
    let batch = || Dispatch::from_records(7, 7, &[record(0, 700), record(700, 1_000)]);
    limits.dispatch(ISSUER, batch());
    debit(&mut limits, 1_000, 2_000);
    limits.dispatch(ISSUER, batch());
    for (issuer, seq, account, day) in [
        (ISSUER, 6, ACCOUNT, 0),
        ([2; 32], 7, ACCOUNT, 0),
        (ISSUER, 7, [3; 16], 0),
        (ISSUER, 7, ACCOUNT, 1),
    ] {
        limits.observe_status(issuer, seq, &[(account, day)]);
        assert_eq!(limits.classify(policy(0, 2, 2), 2).0, Class::Standard);
    }
    // The first second overlapped another node. The second was earned in flight.
    limits.observe_status(ISSUER, 7, &[(ACCOUNT, 0)]);
    assert_eq!(limits.classify(policy(0, 2, 2), 2).0, Class::Priority);
    limits.observe_status(ISSUER, 8, &[(ACCOUNT, 0)]);
    debit(&mut limits, 2_000, 3_000);
    assert_eq!(limits.classify(policy(0, 3, 2), 3).0, Class::Standard);
}

#[test]
fn a_limit_increase_adds_only_the_increment_and_a_new_day_starts_fresh() {
    let mut limits = Limits::default();
    limits.bind(ISSUER);
    limits.classify(policy(0, 1, 1), 0);
    debit(&mut limits, 0, 1_000);
    assert_eq!(limits.classify(policy(0, 2, 1), 1).0, Class::Standard);
    assert_eq!(limits.classify(policy(0, 3, 2), 1).0, Class::Priority);
    debit(&mut limits, 1_000, 2_000);
    assert_eq!(limits.classify(policy(0, 3, 2), 2).0, Class::Standard);
    limits.expire(DAY_SECONDS);
    assert_eq!(
        limits.classify(policy(1, 1, 1), DAY_SECONDS).0,
        Class::Priority
    );
    debit(&mut limits, DAY_MILLIS - 500, DAY_MILLIS + 500);
    limits.dispatch(ISSUER, Dispatch::from_records(9, 9, &[record(0, 2_000)]));
    limits.observe_status(ISSUER, 9, &[(ACCOUNT, 1)]);
    assert_eq!(
        limits.classify(policy(1, 1, 1), DAY_SECONDS).0,
        Class::Priority
    );
    debit(&mut limits, DAY_MILLIS + 500, DAY_MILLIS + 1_000);
    assert_eq!(
        limits.classify(policy(1, 1, 1), DAY_SECONDS + 1).0,
        Class::Standard
    );
}

#[test]
fn a_lookup_during_retry_can_only_overlap_the_sent_amount() {
    let mut limits = Limits::default();
    limits.bind(ISSUER);
    limits.classify(policy(0, 1, 90), 0);
    debit(&mut limits, 0, 50_000);
    let batch = || Dispatch::from_records(4, 2, &[record(0, 50_000)]);
    limits.dispatch(ISSUER, batch());
    debit(&mut limits, 50_000, 89_999);
    limits.dispatch(ISSUER, batch());
    assert_eq!(limits.classify(policy(0, 2, 40), 90).0, Class::Priority);
    debit(&mut limits, 89_999, 90_000);
    assert_eq!(limits.classify(policy(0, 2, 40), 90).0, Class::Standard);
    limits.finish(ISSUER, 4);
    limits.dispatch(ISSUER, batch());
    limits.finish(ISSUER, 4);
    assert_eq!(limits.classify(policy(0, 2, 40), 90).0, Class::Standard);
}

#[test]
fn rollback_across_a_receipt_only_publishes_previously_uncovered_gaps() {
    let mut limits = Limits::default();
    limits.bind(ISSUER);
    limits.classify(policy(0, 1, 10), 0);
    debit(&mut limits, 1_000, 2_000);
    debit(&mut limits, 3_000, 4_000);
    limits.dispatch(
        ISSUER,
        Dispatch::from_records(1, 1, &[record(1_000, 2_000), record(3_000, 4_000)]),
    );
    limits.finish(ISSUER, 1);
    let mut gaps = Vec::new();
    let span = |start_ms, end_ms| PrioritySpan {
        account: ACCOUNT,
        start_ms,
        end_ms,
    };
    limits.debit(span(0, 5_000), &mut gaps);
    limits.debit(span(2_500, 4_500), &mut gaps);
    assert_eq!(
        gaps,
        [span(0, 1_000), span(2_000, 3_000), span(4_000, 5_000)]
    );
    debit(&mut limits, 5_000, 9_999);
    assert_eq!(limits.classify(policy(0, 2, 8), 10).0, Class::Priority);
    debit(&mut limits, 9_999, 10_000);
    assert_eq!(limits.classify(policy(0, 2, 8), 10).0, Class::Standard);
}
