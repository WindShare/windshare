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

fn debit(limits: &mut Limits, start_ms: u64, end_ms: u64) {
    limits.debit(PrioritySpan {
        account: ACCOUNT,
        start_ms,
        end_ms,
    });
}

#[test]
fn only_a_covering_balance_settles_received_service_once() {
    let mut limits = Limits::default();
    limits.bind(ISSUER);
    assert_eq!(limits.classify(policy(0, 1, 2), 0).0, Class::Priority);
    debit(&mut limits, 0, 1_000);
    limits.received(ISSUER, 7, &[(ACCOUNT, 0, 700), (ACCOUNT, 0, 300)]);
    debit(&mut limits, 1_000, 2_000);
    limits.received(ISSUER, 7, &[(ACCOUNT, 0, 1_000)]);
    for (issuer, seq, account, day) in [
        (ISSUER, 6, ACCOUNT, 0),
        ([2; 32], 7, ACCOUNT, 0),
        (ISSUER, 7, [3; 16], 0),
        (ISSUER, 7, ACCOUNT, 1),
    ] {
        limits.reconcile(issuer, seq, &[(account, day)]);
        assert_eq!(limits.classify(policy(0, 2, 2), 2).0, Class::Standard);
    }
    // The first second overlapped another node. The second was earned in flight.
    limits.reconcile(ISSUER, 7, &[(ACCOUNT, 0)]);
    assert_eq!(limits.classify(policy(0, 2, 2), 2).0, Class::Priority);
    limits.reconcile(ISSUER, 8, &[(ACCOUNT, 0)]);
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
    limits.received(ISSUER, 9, &[(ACCOUNT, 0, 2_000)]);
    limits.reconcile(ISSUER, 9, &[(ACCOUNT, 1)]);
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
