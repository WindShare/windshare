use super::*;
use std::collections::BTreeMap;
use windshare_relay_access::AccountId;

const ISSUER: [u8; 32] = [7; 32];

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
fn a_full_queue_without_a_grant_never_spends_priority() {
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(625_000), start);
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
                remaining_bytes: 100_000_000,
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
                // Consume the full cold-start credit so competition starts on the first pass.
                state.offer(*lane, std::iter::repeat(MAX_FRAME), at.monotonic);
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
    refresh(2, 401, 200);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Priority);
}
