use super::*;
use crate::node::access::{Quota, QuotaBalance, Service};
use windshare_relay_access::{
    Attribution,
    entitlement::{Class, Entitlement},
};

const ISSUER: Issuer = [7; 32];
const ACCOUNT: AccountId = [1; 16];

impl PriorityLedger {
    fn classify(
        &mut self,
        policy: SchedulingPolicy,
        settled_epoch: u64,
        second: u64,
    ) -> SchedulingDecision {
        let policy = match policy {
            SchedulingPolicy::Account {
                issuer,
                account,
                quota,
                ..
            } => SchedulingPolicy::Account {
                issuer,
                account,
                quota,
                settled_epoch,
            },
            fixed @ SchedulingPolicy::Fixed(_) => fixed,
        };
        self.classify_at(policy, Duration::from_secs(second))
    }
}

fn policy(day: u64, version: u64, seconds: u64) -> SchedulingPolicy {
    SchedulingPolicy::Account {
        issuer: ISSUER,
        account: ACCOUNT,
        quota: Some(Quota {
            day,
            version,
            valid_until: day * DAY_SECONDS + 3_600,
            balance: Some(QuotaBalance {
                remaining_bytes: 1_000_000 - version,
                remaining_priority_seconds: seconds,
            }),
        }),
        settled_epoch: 0,
    }
}

fn debit_with_seed(
    ledger: &mut PriorityLedger,
    start_ms: u64,
    end_ms: u64,
    baseline: Option<AuthorityBaseline>,
) -> Vec<PrioritySpan> {
    let mut output = Vec::new();
    ledger.debit(
        PrioritySpan {
            account: ACCOUNT,
            start_ms,
            end_ms,
        },
        &mut output,
        |_, _, _, _| baseline,
    );
    output
}

#[test]
fn idle_classification_does_not_allocate_ledger_entries() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    assert_eq!(
        ledger.classify(policy(0, 1, 600), 0, 0),
        SchedulingDecision::Authority(Allowance::Available)
    );
    assert_eq!(ledger.tracked_accounts(), 0);
    debit_with_seed(
        &mut ledger,
        0,
        1_000,
        Some(AuthorityBaseline::from_seconds(1, 600)),
    );
    assert_eq!(ledger.tracked_accounts(), 1);
}

#[test]
fn cold_start_debit_seeds_baseline_and_missing_seed_never_falsely_exhausts() {
    // When a baseline is available on first debit, hitting the limit exhausts immediately.
    let mut seeded = PriorityLedger::default();
    seeded.bind(ISSUER);
    seeded.take_change();
    debit_with_seed(
        &mut seeded,
        0,
        1_000,
        Some(AuthorityBaseline::from_seconds(1, 1)),
    );
    assert!(seeded.take_change());
    assert_eq!(seeded.take_exhaustions().len(), 1);
    assert_eq!(
        seeded.classify(policy(0, 1, 1), 0, 1),
        SchedulingDecision::LocalPriorityExhausted
    );

    // When no baseline is seeded yet, the first debit must not falsely exhaust;
    // it triggers a refresh that seeds the baseline cleanly on the next classify.
    let mut unseeded = PriorityLedger::default();
    unseeded.bind(ISSUER);
    unseeded.take_change();
    debit_with_seed(&mut unseeded, 0, 150, None);
    assert!(unseeded.take_change());
    assert!(unseeded.take_exhaustions().is_empty());
    assert_eq!(
        unseeded.classify(policy(0, 1, 600), 0, 1),
        SchedulingDecision::Authority(Allowance::Available)
    );
    debit_with_seed(&mut unseeded, 150, 600_000, None);
    assert_eq!(
        unseeded.classify(policy(0, 1, 600), 0, 600),
        SchedulingDecision::LocalPriorityExhausted
    );
}

#[test]
fn single_node_ten_minutes_exhausts_immediately_and_dual_node_parallel_never_double_counts() {
    let mut node_a = PriorityLedger::default();
    let mut node_b = PriorityLedger::default();
    node_a.bind(ISSUER);
    node_b.bind(ISSUER);

    // Simulate 10 minutes (10 * 60s) of concurrent congested transfers on two
    // relays where node A reports 30s ahead of node B's status refreshes.
    let initial = Some(AuthorityBaseline::from_seconds(1, 600));
    let mut version = 1u64;
    let mut authority_remaining = 600u64;
    let mut settled_a = 0u64;
    let mut settled_b = 0u64;

    for minute in 0..10u64 {
        let start = minute * 60_000;
        let mid = start + 30_000;
        let end = start + 60_000;

        // First half-minute on both nodes.
        debit_with_seed(&mut node_a, start, mid, initial);
        debit_with_seed(&mut node_b, start, mid, initial);

        // Node A flushes and reports at the half-minute mark.
        let epoch_a = node_a.advance_epoch();
        version += 1;
        authority_remaining -= 30;
        settled_a = epoch_a;
        let snap = policy(0, version, authority_remaining);
        assert_eq!(
            node_a.classify(snap, settled_a, mid / 1_000).class(),
            Class::Priority
        );
        // Node B observes the peer-driven balance drop while still active.
        assert_eq!(
            node_b.classify(snap, settled_b, mid / 1_000).class(),
            Class::Priority
        );

        // Second half-minute on both nodes (last minute stops 1ms before exhaustion).
        let final_end = if minute == 9 { end - 1 } else { end };
        debit_with_seed(&mut node_a, mid, final_end, initial);
        debit_with_seed(&mut node_b, mid, final_end, initial);

        if minute < 9 {
            // Node B reports the full minute; authority unions and charges only the new 30s.
            let epoch_b = node_b.advance_epoch();
            version += 1;
            authority_remaining -= 30;
            settled_b = epoch_b;
            let snap = policy(0, version, authority_remaining);
            assert_eq!(
                node_a.classify(snap, settled_a, end / 1_000).class(),
                Class::Priority
            );
            assert_eq!(
                node_b.classify(snap, settled_b, end / 1_000).class(),
                Class::Priority
            );
        }
    }

    // Both nodes stay Priority at 599.999s and flip to Standard on the exact 600s boundary.
    let snap = policy(0, version, authority_remaining);
    assert_eq!(
        node_a.classify(snap, settled_a, 600).class(),
        Class::Priority
    );
    assert_eq!(
        node_b.classify(snap, settled_b, 600).class(),
        Class::Priority
    );

    debit_with_seed(&mut node_a, 599_999, 600_000, initial);
    debit_with_seed(&mut node_b, 599_999, 600_000, initial);
    assert_eq!(
        node_a.classify(snap, settled_a, 600),
        SchedulingDecision::LocalPriorityExhausted
    );
    assert_eq!(
        node_b.classify(snap, settled_b, 600),
        SchedulingDecision::LocalPriorityExhausted
    );
}

#[test]
fn clock_rollback_clips_local_overlap_while_publishing_full_spans() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    let initial = Some(AuthorityBaseline::from_seconds(1, 50));

    let first = debit_with_seed(&mut ledger, 10_000, 30_000, initial);
    let rolled_back = debit_with_seed(&mut ledger, 20_000, 40_000, initial);
    assert_eq!(
        first,
        [PrioritySpan {
            account: ACCOUNT,
            start_ms: 10_000,
            end_ms: 30_000,
        }]
    );
    assert_eq!(
        rolled_back,
        [PrioritySpan {
            account: ACCOUNT,
            start_ms: 20_000,
            end_ms: 40_000,
        }]
    );

    // Authority unions [10s, 30s] and [20s, 40s] into 30s (remaining 20s).
    let epoch = ledger.advance_epoch();
    assert_eq!(
        ledger.classify(policy(0, 2, 20), epoch, 40).class(),
        Class::Priority
    );
    debit_with_seed(&mut ledger, 40_000, 59_999, initial);
    assert_eq!(
        ledger.classify(policy(0, 2, 20), epoch, 60).class(),
        Class::Priority
    );
    debit_with_seed(&mut ledger, 59_999, 60_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 2, 20), epoch, 60),
        SchedulingDecision::LocalPriorityExhausted
    );
}

#[test]
fn post_checkpoint_spend_survives_settlement_and_residual_drift_self_heals() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    let initial = Some(AuthorityBaseline::from_seconds(1, 100));

    // Spend 60s, checkpoint, then earn 40s more before the first batch settles.
    debit_with_seed(&mut ledger, 0, 60_000, initial);
    let epoch1 = ledger.advance_epoch();
    debit_with_seed(&mut ledger, 60_000, 100_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 1, 100), 0, 100),
        SchedulingDecision::LocalPriorityExhausted
    );

    // Authority processes epoch1 (60s -> remaining 40s) and marks epoch1 settled.
    // The 40s earned after checkpoint must stay reserved, keeping Standard.
    assert_eq!(
        ledger.classify(policy(0, 2, 40), epoch1, 100),
        SchedulingDecision::LocalPriorityExhausted
    );

    // Now simulate an admin limit increase (+40s) arriving in the same update as
    // epoch2's 40s report so the net balance stays 40s (decrease_ms == 0).
    let epoch2 = ledger.advance_epoch();
    debit_with_seed(&mut ledger, 100_000, 101_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 3, 40), epoch2, 101).class(),
        Class::Priority
    );
    // The 40s in-flight phantom debt retired cleanly, while the new 1s survived.
    debit_with_seed(&mut ledger, 101_000, 139_999, initial);
    assert_eq!(
        ledger.classify(policy(0, 3, 40), epoch2, 140).class(),
        Class::Priority
    );
    debit_with_seed(&mut ledger, 139_999, 140_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 3, 40), epoch2, 140),
        SchedulingDecision::LocalPriorityExhausted
    );
}

#[test]
fn limit_increase_day_rollover_and_authority_precedence() {
    let mut ledger = PriorityLedger::default();
    ledger.bind(ISSUER);
    let initial = Some(AuthorityBaseline::from_seconds(1, 1));

    debit_with_seed(&mut ledger, 0, 1_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 2, 1), 0, 1),
        SchedulingDecision::LocalPriorityExhausted
    );
    // A limit increase adds only the increment (+1s).
    assert_eq!(
        ledger.classify(policy(0, 3, 2), 0, 1).class(),
        Class::Priority
    );
    debit_with_seed(&mut ledger, 1_000, 2_000, initial);
    assert_eq!(
        ledger.classify(policy(0, 3, 2), 0, 2),
        SchedulingDecision::LocalPriorityExhausted
    );

    // Authority exhaustion and staleness take precedence over local exhaustion.
    assert_eq!(
        ledger.classify(policy(0, 4, 0), 0, 3),
        SchedulingDecision::Authority(Allowance::PrioritySpent)
    );
    assert_eq!(
        ledger.classify(policy(0, 4, 0), 0, 3_600),
        SchedulingDecision::Authority(Allowance::Stale)
    );

    // UTC day rollover drops expired day entries cleanly.
    ledger.expire(DAY_SECONDS);
    assert_eq!(ledger.tracked_accounts(), 0);
    assert_eq!(
        ledger.classify(policy(1, 1, 1), 0, DAY_SECONDS).class(),
        Class::Priority
    );
}

fn seed_from_access(
    ledger: &mut PriorityLedger,
    access: &Service,
    start_ms: u64,
    end_ms: u64,
) -> Vec<(u64, u64, bool)> {
    let mut output = Vec::new();
    let mut observed = Vec::new();
    ledger.debit(
        PrioritySpan {
            account: ACCOUNT,
            start_ms,
            end_ms,
        },
        &mut output,
        |issuer, account, day, now| {
            let seeded = access
                .priority_baseline(issuer, account, day, now)
                .map(|(version, seconds)| AuthorityBaseline::from_seconds(version, seconds));
            observed.push((day, now, seeded.is_some()));
            seeded
        },
    );
    observed
}

fn access_with_day0_quota(valid_until: u64, refreshed_at: u64) -> Service {
    let access = Service::default();
    assert!(access.refresh(
        ISSUER,
        ACCOUNT,
        Entitlement {
            day: 0,
            version: 1,
            valid_until,
            remaining_bytes: 1_000_000,
            remaining_priority_seconds: 1,
        },
        refreshed_at,
    ));
    access
}

#[test]
fn cold_start_seed_respects_half_open_second_and_midnight_boundaries() {
    // A span crossing UTC midnight yields `[DAY_MILLIS - 1_000, DAY_MILLIS)` on day 0.
    // Its last included millisecond belongs to `DAY_SECONDS - 1`, so day 0 seeds cleanly.
    let midnight_access = access_with_day0_quota(DAY_SECONDS, DAY_SECONDS - 10);
    let mut midnight_ledger = PriorityLedger::default();
    midnight_ledger.bind(ISSUER);
    midnight_ledger.take_change();
    assert_eq!(
        seed_from_access(
            &mut midnight_ledger,
            &midnight_access,
            DAY_MILLIS - 1_000,
            DAY_MILLIS + 150,
        ),
        vec![(0, DAY_SECONDS - 1, true), (1, DAY_SECONDS, false)]
    );
    assert!(midnight_ledger.take_change());
    assert_eq!(midnight_ledger.take_exhaustions().len(), 1);
    assert_eq!(
        midnight_ledger.classify_at(
            midnight_access.classifier()(Attribution::Account {
                issuer: ISSUER,
                account: ACCOUNT,
                credential: ACCOUNT,
            }),
            Duration::from_secs(DAY_SECONDS - 1),
        ),
        SchedulingDecision::LocalPriorityExhausted
    );

    // An interval ending exactly at `valid_until * 1000` is wholly inside the valid window,
    // while extending 1 ms past `valid_until` must treat the snapshot as stale.
    let intraday_access = access_with_day0_quota(200, 100);
    let mut exact_end = PriorityLedger::default();
    exact_end.bind(ISSUER);
    exact_end.take_change();
    assert_eq!(
        seed_from_access(&mut exact_end, &intraday_access, 199_000, 200_000),
        vec![(0, 199, true)]
    );
    assert!(exact_end.take_change());
    assert_eq!(exact_end.take_exhaustions().len(), 1);

    let mut past_end = PriorityLedger::default();
    past_end.bind(ISSUER);
    past_end.take_change();
    assert_eq!(
        seed_from_access(&mut past_end, &intraday_access, 199_850, 200_001),
        vec![(0, 200, false)]
    );
    assert!(past_end.take_change());
    assert!(past_end.take_exhaustions().is_empty());
}
