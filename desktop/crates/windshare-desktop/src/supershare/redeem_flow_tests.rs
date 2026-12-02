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
    let code = canonical_code("ws-WSoi-labc-defg-hijk").unwrap();
    assert_eq!(code, "WS011ABCDEFGH1JK");
    assert_eq!(canonical_code(&code).as_deref(), Some(code.as_str()));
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
    flow.reject_invalid();
    assert_eq!(flow.status(state), Redemption::Invalid);
    assert!(flow.can_edit(state));
    assert_eq!(key, flow.key(&code).unwrap());
    flow.changed(state);
    assert_eq!(flow.status(state), Redemption::Ready);
    assert_eq!(key, flow.key(&code).unwrap());
    flow.start(Some("final".into()));
    flow.finish("final", RedemptionStatus::Invalid, &mut state, UNIX_EPOCH);
    let fresh = flow.key(&code).unwrap();
    assert_ne!(fresh, key);
    flow.changed(state);
    assert_eq!(fresh, flow.key(&code).unwrap());
    let other = canonical_code("WS-1234-5678-9ABC-DEFG").unwrap();
    let rotated = flow.key(&other).unwrap();
    assert_ne!(rotated, fresh);
    assert_ne!(rotated, flow.key(&code).unwrap());
}

#[test]
fn canonical_code_matches_server_format_and_rejects_malformed_inputs() {
    assert_eq!(
        canonical_code(" \u{feff}ws- WSoi-labc\u{00a0}defg\u{3000}hijk\u{feff} ").as_deref(),
        Some("WS011ABCDEFGH1JK"),
    );
    assert_eq!(
        canonical_code("0123456789ABCDEF").as_deref(),
        Some("0123456789ABCDEF"),
    );
    assert_eq!(
        canonical_code("GHJKMNPQRSTVWXYZ").as_deref(),
        Some("GHJKMNPQRSTVWXYZ"),
    );
    assert_eq!(
        canonical_code("WS-0000-0000-0000-0000").as_deref(),
        Some("0000000000000000"),
    );

    let oversized = "A".repeat(300 * 1024);
    for invalid in [
        "",
        "   ",
        "\u{feff}",
        "---",
        " - - ",
        "UUUUUUUUUUUUUUUU",
        "WS-U000-0000-0000-0000",
        "WS-0000-0000-0000-000",
        "0000-0000-0000-000",
        "AB0000000000000000",
        "WS-0000-0000-0000-00000",
        "WS-0000\u{0085}0000-0000-0000",
        "WS-0000-0000-0000-000!",
        "WS-中文-0000-0000-0000",
        "https://share.example/tVW-68OSeLBZTpU-#secret",
        oversized.as_str(),
    ] {
        assert_eq!(
            canonical_code(invalid),
            None,
            "unexpectedly accepted {invalid:?}"
        );
    }
}

#[test]
fn enter_keeps_redeem_page_while_checking_and_returns_to_enabled_once_finished() {
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, UNIX_EPOCH);
    state.page = Page::Redeem { plan: Plan::Month };

    let mut flow = RedeemFlow::default();
    flow.start(Some("op-1".into()));
    assert!(flow.is_checking(state));

    flow.enter(&mut state);
    assert_eq!(state.page, Page::Redeem { plan: Plan::Month });

    // Once redemption fails, returning to SuperShare restores the active Enabled page
    // while preserving the failure status for when the user opens Redeem again.
    flow.finish("op-1", RedemptionStatus::Invalid, &mut state, UNIX_EPOCH);
    assert!(!flow.is_checking(state));
    flow.enter(&mut state);
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::Month,
            payment: Some(Payment::Alipay),
        }
    );
    assert_eq!(flow.status(state), Redemption::Invalid);

    // Succeeding transitions to ActivationComplete, and subsequent enter() settles to Enabled.
    state.page = Page::Redeem { plan: Plan::Month };
    flow.start(Some("op-2".into()));
    flow.finish(
        "op-2",
        RedemptionStatus::Succeeded {
            plan: SuperSharePlan::LongTerm,
        },
        &mut state,
        UNIX_EPOCH,
    );
    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));
    flow.enter(&mut state);
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::LongTerm,
            payment: None,
        }
    );
}

#[test]
fn enter_preserves_redeem_failure_when_not_yet_activated() {
    let mut state = State::default();
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();
    flow.start(Some("op".into()));
    flow.finish("op", RedemptionStatus::Unavailable, &mut state, UNIX_EPOCH);
    flow.enter(&mut state);
    assert_eq!(
        state.page,
        Page::Redeem {
            plan: Plan::LongTerm,
        }
    );
    assert_eq!(flow.status(state), Redemption::Unavailable);
}
