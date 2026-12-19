use super::*;
use crate::node::access::{Quota, QuotaBalance};
use windshare_relay_access::entitlement::Class;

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

fn debit(ledger: &mut PriorityLedger, start_ms: u64, end_ms: u64) {
    ledger.debit(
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
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    assert_eq!(ledger.classify(policy(0, 1, 2), 0).class(), Class::Priority);
    debit(&mut ledger, 0, 1_000);
    let batch = || Dispatch::from_records(7, 7, &[record(0, 700), record(700, 1_000)]);
    ledger.dispatch(ISSUER, batch());
    debit(&mut ledger, 1_000, 2_000);
    ledger.dispatch(ISSUER, batch());
    for (issuer, seq, account, day) in [
        (ISSUER, 6, ACCOUNT, 0),
        ([2; 32], 7, ACCOUNT, 0),
        (ISSUER, 7, [3; 16], 0),
        (ISSUER, 7, ACCOUNT, 1),
    ] {
        ledger.observe_status(issuer, seq, vec![(account, day)]);
        assert_eq!(ledger.classify(policy(0, 2, 2), 2).class(), Class::Standard);
    }
    // The first second overlapped another node. The second was earned in flight.
    ledger.observe_status(ISSUER, 7, vec![(ACCOUNT, 0)]);
    assert_eq!(ledger.classify(policy(0, 2, 2), 2).class(), Class::Priority);
    ledger.observe_status(ISSUER, 8, vec![(ACCOUNT, 0)]);
    debit(&mut ledger, 2_000, 3_000);
    assert_eq!(ledger.classify(policy(0, 3, 2), 3).class(), Class::Standard);
}

#[test]
fn a_limit_increase_adds_only_the_increment_and_a_new_day_starts_fresh() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    ledger.classify(policy(0, 1, 1), 0);
    debit(&mut ledger, 0, 1_000);
    assert_eq!(ledger.classify(policy(0, 2, 1), 1).class(), Class::Standard);
    assert_eq!(ledger.classify(policy(0, 3, 2), 1).class(), Class::Priority);
    debit(&mut ledger, 1_000, 2_000);
    assert_eq!(ledger.classify(policy(0, 3, 2), 2).class(), Class::Standard);
    ledger.expire(DAY_SECONDS);
    assert_eq!(
        ledger.classify(policy(1, 1, 1), DAY_SECONDS).class(),
        Class::Priority
    );
    debit(&mut ledger, DAY_MILLIS - 500, DAY_MILLIS + 500);
    ledger.dispatch(ISSUER, Dispatch::from_records(9, 9, &[record(0, 2_000)]));
    ledger.observe_status(ISSUER, 9, vec![(ACCOUNT, 1)]);
    assert_eq!(
        ledger.classify(policy(1, 1, 1), DAY_SECONDS).class(),
        Class::Priority
    );
    debit(&mut ledger, DAY_MILLIS + 500, DAY_MILLIS + 1_000);
    assert_eq!(
        ledger.classify(policy(1, 1, 1), DAY_SECONDS + 1).class(),
        Class::Standard
    );
}

#[test]
fn concurrent_service_keeps_the_same_balance_on_either_side_of_dispatch() {
    for refresh_first in [true, false] {
        let mut ledger = PriorityLedger::default();
        ledger.bind(ISSUER);
        ledger.classify(policy(0, 1, 90), 0);
        debit(&mut ledger, 0, 50_000);
        let refreshed = policy(0, 2, 40);
        if refresh_first {
            assert_eq!(ledger.classify(refreshed, 50).class(), Class::Priority);
        }
        ledger.dispatch(ISSUER, Dispatch::from_records(1, 1, &[record(0, 50_000)]));
        assert_eq!(ledger.classify(refreshed, 50).class(), Class::Priority);
        debit(&mut ledger, 50_000, 89_999);
        ledger.finish(ISSUER, 1);
        assert_eq!(ledger.classify(refreshed, 90).class(), Class::Priority);
        debit(&mut ledger, 89_999, 90_000);
        assert_eq!(ledger.classify(refreshed, 90).class(), Class::Standard);
    }
}

#[test]
fn a_retried_batch_cannot_spend_the_same_balance_drop_twice() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    ledger.classify(policy(0, 1, 90), 0);
    debit(&mut ledger, 0, 50_000);
    let batch = || Dispatch::from_records(4, 2, &[record(0, 50_000)]);
    ledger.dispatch(ISSUER, batch());
    debit(&mut ledger, 50_000, 89_999);
    ledger.dispatch(ISSUER, batch());
    assert_eq!(
        ledger.classify(policy(0, 2, 40), 90).class(),
        Class::Priority
    );
    debit(&mut ledger, 89_999, 90_000);
    assert_eq!(
        ledger.classify(policy(0, 2, 40), 90).class(),
        Class::Standard
    );
    ledger.finish(ISSUER, 4);
    ledger.dispatch(ISSUER, batch());
    ledger.finish(ISSUER, 4);
    assert_eq!(
        ledger.classify(policy(0, 2, 40), 90).class(),
        Class::Standard
    );
}

#[test]
fn rollback_across_a_receipt_only_publishes_previously_uncovered_gaps() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    ledger.classify(policy(0, 1, 10), 0);
    debit(&mut ledger, 1_000, 2_000);
    debit(&mut ledger, 3_000, 4_000);
    ledger.dispatch(
        ISSUER,
        Dispatch::from_records(1, 1, &[record(1_000, 2_000), record(3_000, 4_000)]),
    );
    ledger.finish(ISSUER, 1);
    let mut gaps = Vec::new();
    let span = |start_ms, end_ms| PrioritySpan {
        account: ACCOUNT,
        start_ms,
        end_ms,
    };
    ledger.debit(span(0, 5_000), &mut gaps);
    ledger.debit(span(2_500, 4_500), &mut gaps);
    assert_eq!(
        gaps,
        [span(0, 1_000), span(2_000, 3_000), span(4_000, 5_000)]
    );
    debit(&mut ledger, 5_000, 9_999);
    assert_eq!(
        ledger.classify(policy(0, 2, 8), 10).class(),
        Class::Priority
    );
    debit(&mut ledger, 9_999, 10_000);
    assert_eq!(
        ledger.classify(policy(0, 2, 8), 10).class(),
        Class::Standard
    );
}

#[test]
fn successive_remote_charges_can_cover_separate_local_batches() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    ledger.classify(policy(0, 1, 90), 0);
    debit(&mut ledger, 0, 30_000);
    let first = policy(0, 2, 60);
    assert_eq!(ledger.classify(first, 30).class(), Class::Priority);
    ledger.dispatch(ISSUER, Dispatch::from_records(1, 1, &[record(0, 30_000)]));
    debit(&mut ledger, 30_000, 70_000);
    // The first interval was already reflected at dispatch. The second
    // balance arrives with its receipt and includes another node's next 40s.
    ledger.finish(ISSUER, 1);
    let second = policy(0, 3, 20);
    assert_eq!(ledger.classify(second, 70).class(), Class::Priority);
    ledger.dispatch(
        ISSUER,
        Dispatch::from_records(2, 2, &[record(30_000, 70_000)]),
    );
    debit(&mut ledger, 70_000, 90_000);
    ledger.observe_status(ISSUER, 2, vec![(ACCOUNT, 0)]);
    ledger.finish(ISSUER, 2);
    assert_eq!(ledger.classify(second, 90).class(), Class::Standard);
}

#[test]
fn a_balance_drop_cannot_be_banked_for_later_service() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    ledger.classify(policy(0, 1, 90), 0);
    debit(&mut ledger, 0, 5_000);
    let refreshed = policy(0, 2, 40);
    assert_eq!(ledger.classify(refreshed, 50).class(), Class::Priority);
    debit(&mut ledger, 50_000, 89_999);
    let renewed = policy(0, 3, 40);
    assert_eq!(ledger.classify(renewed, 90).class(), Class::Priority);
    debit(&mut ledger, 89_999, 90_000);
    let local = ledger.classify(renewed, 90);
    assert_eq!(local, SchedulingDecision::LocalPriorityExhausted);
    assert_eq!(local.authority_allowance(), Some(Allowance::Available));
    assert_eq!(local.class(), Class::Standard);
    let confirmed = ledger.classify(policy(0, 4, 0), 91);
    assert_eq!(
        confirmed,
        SchedulingDecision::Authority(Allowance::PrioritySpent)
    );
    assert_eq!(confirmed.class(), Class::Standard);
    let expired = ledger.classify(policy(0, 4, 0), 300);
    assert_eq!(expired, SchedulingDecision::Authority(Allowance::Stale));
    assert_eq!(expired.class(), Class::Lowest);
}
