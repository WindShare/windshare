use super::*;
use std::collections::BTreeMap;
use windshare_relay_access::AccountId;

const ISSUER: [u8; 32] = [7; 32];

impl Governor {
    pub(in crate::node) fn test_class(&self, attribution: Attribution, now: u64) -> Class {
        let mut state = self.state.lock().unwrap();
        state.limits.bind(self.usage.reporting_issuer().unwrap());
        state
            .limits
            .classify(self.access.classifier()(attribution), now)
            .0
    }

    pub(in crate::node) fn test_record_service(&self, span: PrioritySpan) {
        let mut state = self.state.lock().unwrap();
        state.limits.debit(span);
        state.pending_priority.push(span);
    }
}

fn account(id: u8) -> Attribution {
    Attribution::Account {
        issuer: ISSUER,
        account: [id; 16],
        credential: [id; 16],
    }
}

fn sample(start: Instant, ms: u64) -> Sample {
    Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(100_900 + ms),
    }
}

#[test]
fn unrelated_wakes_cannot_change_service_for_the_same_grants() {
    let ordinary = run_refills(&[0, 5_000, 10_000]);
    let noisy = run_refills(&[0, 4_900, 5_000, 9_900, 10_000]);
    assert_eq!(ordinary.0.len(), 400);
    assert_eq!(ordinary.1, 1_000);
    assert_eq!(ordinary.0, noisy.0);
    assert_eq!(ordinary.1, noisy.1);
}

fn run_refills(offsets_us: &[u64]) -> (Vec<(u64, u64)>, u64) {
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(1_000_000), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes = [(1, Class::Priority), (2, Class::Standard)].map(|(id, class)| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                class,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let mut grants = Vec::new();
    let mut spans = Vec::new();
    for n in 0..200 {
        for &offset in offsets_us {
            let us = n * 10_000 + offset;
            let at = Sample {
                monotonic: start + Duration::from_micros(us),
                utc: Duration::from_micros(us),
            };
            if offset == 0 {
                for (lane, _) in &lanes {
                    state.offer(*lane, std::iter::once(5_000), at.monotonic);
                }
            }
            spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
            for (_, window) in &lanes {
                while let Some((id, _)) = state.take(WriterId::from(window.as_ref())) {
                    grants.push((id, us));
                }
            }
            if offset == 5_000 {
                // The first actor has emptied its queue before the competing frame fits.
                spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
            }
        }
    }
    let duration = spans.iter().map(|span| span.end_ms - span.start_ms).sum();
    (grants, duration)
}

#[test]
fn a_full_queue_without_a_grant_never_spends_priority() {
    let mut state = State::new();
    let start = Instant::now();
    // A full frame costs more than the qualifying interval, and only two fit.
    state.pacing.node.configure(Some(400_000), start);
    let lanes = [1, 2, 3, 4].map(|id| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                Class::Priority,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (id, lane, window)
    });
    let mut granted = std::collections::BTreeSet::new();
    let mut spans = Vec::new();
    for ms in (0..=200).step_by(5) {
        let at = sample(start, ms);
        for (_, lane, _) in &lanes {
            state.offer(*lane, std::iter::repeat(MAX_FRAME), at.monotonic);
        }
        spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
        for (id, _, window) in &lanes {
            while state.take(WriterId::from(window.as_ref())).is_some() {
                granted.insert([*id; 16]);
            }
        }
    }
    spans.extend(state.close_contention(sample(start, 200)));
    assert_eq!(granted.len(), 2);
    let mut charged: BTreeMap<AccountId, u64> = BTreeMap::new();
    for span in spans {
        *charged.entry(span.account).or_default() += span.end_ms - span.start_ms;
    }
    assert!(!charged.is_empty());
    assert!(charged.keys().all(|id| granted.contains(id)));
}

#[test]
fn local_exhaustion_survives_renewal_until_the_authority_reconciles_it() {
    use windshare_relay_access::entitlement::Entitlement;
    let access = Service::default();
    let refresh = |version, valid_until, now| {
        assert!(access.refresh(
            ISSUER,
            [1; 16],
            Entitlement {
                day: 0,
                version,
                valid_until,
                remaining_bytes: 100_000_000 - version,
                remaining_priority_seconds: 1
            },
            now
        ));
    };
    refresh(1, 200, 100);
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access.clone(), usage);
    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    state.pacing.node.configure(Some(1_000_000), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes = [1, 2].map(|id| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                Class::Lowest,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let priority = lanes[0].0;
    for ms in (0..=1_000).step_by(5) {
        let at = sample(start, ms);
        let _ = governor.schedule_locked(&mut state, None, at, |state| {
            for (lane, _) in &lanes {
                // One frame per tick keeps the service boundary aligned with local exhaustion.
                state.offer(*lane, std::iter::repeat(5_000), at.monotonic);
            }
        });
        for (_, window) in &lanes {
            while state.take(WriterId::from(window.as_ref())).is_some() {}
        }
        assert_eq!(state.lane_class(priority), Class::Priority);
    }
    // The local transition cannot wait for a clock-second or access revision change.
    state.refresh_classes(&access, 101);
    assert_eq!(state.lane_class(priority), Class::Standard);
    assert_eq!(access.class(account(1), 101).0, Class::Priority);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Lowest);
    refresh(1, 400, 200);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Standard);
    // A different node's byte report advances the version without settling our service.
    refresh(2, 401, 200);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Standard);
}
