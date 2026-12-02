use super::*;
use crate::supershare::{
    payments::Payment,
    state::{Entitlement, MONTH_DURATION, Page},
    storage::Storage,
};
use std::time::UNIX_EPOCH;

#[test]
fn redemption_survives_navigation_and_renews_across_sources_once() {
    let mut state = State::default();
    state.enable(Plan::Month, Payment::WeChat, UNIX_EPOCH);
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();
    flow.start(Some("op".into()));
    state.page.cancel_pending();
    state.page = Page::Offer(Plan::Month);
    state.enter();
    assert_eq!(flow.status(state), Redemption::Checking);
    assert!(!flow.can_edit(state));
    let success = RedemptionStatus::Succeeded {
        plan: SuperSharePlan::Month,
    };
    assert!(
        flow.finish("other", success, &mut state, UNIX_EPOCH)
            .is_none()
    );
    let activation = flow.finish("op", success, &mut state, UNIX_EPOCH).unwrap();
    assert_eq!(
        activation,
        Activation::Redeemed {
            entitlement: Entitlement::Month {
                expires: UNIX_EPOCH + MONTH_DURATION * 2
            }
        }
    );
    assert!(flow.finish("op", success, &mut state, UNIX_EPOCH).is_none());
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("supershare");
    let storage = Storage::at(path.clone());
    storage.save(activation);
    assert!(!std::fs::read_to_string(&path).unwrap().contains("payment="));
    let mut restored = State::with_activation(storage.load(UNIX_EPOCH));
    restored.enter();
    assert_eq!(
        restored.page,
        Page::Enabled {
            plan: Plan::Month,
            payment: None
        }
    );
    restored.enable(Plan::LongTerm, Payment::Alipay, UNIX_EPOCH);
    restored.page = Page::Redeem { plan: Plan::Month };
    flow.changed(restored);
    assert_eq!(flow.status(restored), Redemption::AlreadyLongTerm);
    assert!(!flow.can_edit(restored));
}

#[test]
fn ambiguous_attempts_keep_one_random_identity_until_submitted_code_or_outcome_changes() {
    let mut flow = RedeemFlow::default();
    let mut state = State::default();
    let code = normalized("ws-WSoi-labc-defg-hijk");
    assert_eq!(code, "WS011ABCDEFGH1JK");
    assert_eq!(normalized(&code), code);
    let key = flow.key(&code).unwrap();
    assert_eq!(key.len(), 32);
    for status in [
        RedemptionStatus::Unavailable,
        RedemptionStatus::RateLimited {
            retry_after_seconds: 15,
        },
    ] {
        flow.start(Some("retry".into()));
        flow.finish("retry", status, &mut state, UNIX_EPOCH);
        assert_eq!(key, flow.key(&code).unwrap());
    }
    assert_eq!(
        flow.status(state),
        Redemption::RateLimited {
            retry_after_seconds: 15
        }
    );
    flow.changed(state);
    assert_eq!(flow.status(state), Redemption::Ready);
    assert_eq!(key, flow.key(&code).unwrap());
    flow.start(Some("final".into()));
    flow.finish("final", RedemptionStatus::Invalid, &mut state, UNIX_EPOCH);
    let fresh = flow.key(&code).unwrap();
    assert_ne!(fresh, key);
    flow.changed(state);
    assert_eq!(fresh, flow.key(&code).unwrap());
    let other = normalized("another code");
    let rotated = flow.key(&other).unwrap();
    assert_ne!(rotated, fresh);
    assert_ne!(rotated, flow.key(&code).unwrap());
}
