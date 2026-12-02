use super::*;
use crate::supershare::{
    payments::Payment,
    state::{Entitlement, FocusTarget, MONTH_DURATION, Page},
    storage::Storage,
};
use std::time::{Duration, Instant, UNIX_EPOCH};

#[test]
fn redemption_survives_navigation_and_renews_across_sources_once() {
    let now = Instant::now();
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
    assert_eq!(flow.status(state, now), Redemption::Checking);
    assert!(!flow.can_edit(state));
    let success = RedemptionStatus::Succeeded {
        plan: SuperSharePlan::Month,
    };
    assert!(
        flow.finish("other", success, &mut state, UNIX_EPOCH, now)
            .is_none()
    );
    let activation = flow
        .finish("op", success, &mut state, UNIX_EPOCH, now)
        .unwrap();
    assert_eq!(
        activation,
        Activation::Redeemed {
            entitlement: Entitlement::Month {
                expires: UNIX_EPOCH + MONTH_DURATION * 2
            }
        }
    );
    assert!(
        flow.finish("op", success, &mut state, UNIX_EPOCH, now)
            .is_none()
    );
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
    assert_eq!(flow.status(restored, now), Redemption::AlreadyLongTerm);
    assert!(!flow.can_edit(restored));
}

#[test]
fn ambiguous_attempts_keep_one_random_identity_until_submitted_code_or_outcome_changes() {
    let now = Instant::now();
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
        flow.finish("retry", status, &mut state, UNIX_EPOCH, now);
        assert_eq!(key, flow.key(&code).unwrap());
    }
    assert_eq!(
        flow.status(state, now),
        Redemption::RateLimited {
            retry_after_seconds: NonZeroU32::new(15),
        }
    );
    flow.changed(state);
    assert_eq!(flow.status(state, now), Redemption::Ready);
    assert_eq!(key, flow.key(&code).unwrap());
    flow.reject_invalid();
    assert_eq!(flow.status(state, now), Redemption::Invalid);
    assert!(flow.can_edit(state));
    assert_eq!(key, flow.key(&code).unwrap());
    flow.changed(state);
    assert_eq!(flow.status(state, now), Redemption::Ready);
    assert_eq!(key, flow.key(&code).unwrap());
    flow.start(Some("final".into()));
    flow.finish(
        "final",
        RedemptionStatus::Invalid,
        &mut state,
        UNIX_EPOCH,
        now,
    );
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
    let now = Instant::now();
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, UNIX_EPOCH);
    state.page = Page::Redeem { plan: Plan::Month };

    let mut flow = RedeemFlow::default();
    flow.start(Some("op-1".into()));
    assert!(flow.is_checking(state));

    flow.enter(&mut state, now);
    assert_eq!(state.page, Page::Redeem { plan: Plan::Month });

    // Once redemption fails, returning to SuperShare restores the active Enabled page
    // while preserving the failure status for when the user opens Redeem again.
    flow.finish(
        "op-1",
        RedemptionStatus::Invalid,
        &mut state,
        UNIX_EPOCH,
        now,
    );
    assert!(!flow.is_checking(state));
    flow.enter(&mut state, now);
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::Month,
            payment: Some(Payment::Alipay),
        }
    );
    assert_eq!(flow.status(state, now), Redemption::Invalid);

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
        now,
    );
    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));
    flow.enter(&mut state, now);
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
    let now = Instant::now();
    let mut state = State::default();
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();
    flow.start(Some("op".into()));
    flow.finish(
        "op",
        RedemptionStatus::Unavailable,
        &mut state,
        UNIX_EPOCH,
        now,
    );
    flow.enter(&mut state, now);
    assert_eq!(
        state.page,
        Page::Redeem {
            plan: Plan::LongTerm,
        }
    );
    assert_eq!(flow.status(state, now), Redemption::Unavailable);
}

#[test]
fn rate_limit_counts_down_and_clears_at_deadline_while_preserving_editability_and_key() {
    let t0 = Instant::now();
    let mut state = State::default();
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();
    let code = canonical_code("WS-1234-5678-9ABC-DEFG").unwrap();
    let key = flow.key(&code).unwrap();

    flow.start(Some("op-rl".into()));
    flow.finish(
        "op-rl",
        RedemptionStatus::RateLimited {
            retry_after_seconds: 5,
        },
        &mut state,
        UNIX_EPOCH,
        t0,
    );

    assert!(flow.can_edit(state));
    assert_eq!(
        flow.status(state, t0),
        Redemption::RateLimited {
            retry_after_seconds: NonZeroU32::new(5),
        }
    );
    assert_eq!(
        flow.poll_rate_limit(state, t0),
        RateLimitPoll::Pending {
            next_tick: Duration::from_secs(1),
        }
    );

    // Sub-second elapsed time rounds up so "5s" does not drop to "4s" on the next frame.
    let t_subsec = t0 + Duration::from_millis(120);
    assert_eq!(
        flow.status(state, t_subsec),
        Redemption::RateLimited {
            retry_after_seconds: NonZeroU32::new(5),
        }
    );
    assert_eq!(
        flow.poll_rate_limit(state, t_subsec),
        RateLimitPoll::Pending {
            next_tick: Duration::from_millis(880),
        }
    );

    let t_mid = t0 + Duration::from_millis(4200);
    assert_eq!(
        flow.status(state, t_mid),
        Redemption::RateLimited {
            retry_after_seconds: NonZeroU32::new(1),
        }
    );
    assert_eq!(
        flow.poll_rate_limit(state, t_mid),
        RateLimitPoll::Pending {
            next_tick: Duration::from_millis(800),
        }
    );

    // Reaching the deadline clears status immediately without flashing untimed RetryLater.
    let t_done = t0 + Duration::from_secs(5);
    assert_eq!(flow.status(state, t_done), Redemption::Ready);
    assert_eq!(flow.poll_rate_limit(state, t_done), RateLimitPoll::Expired);
    assert_eq!(flow.poll_rate_limit(state, t_done), RateLimitPoll::Inactive);
    assert_eq!(flow.key(&code).unwrap(), key);
}

#[test]
fn untimed_rate_limit_has_no_timer_and_expired_timed_limit_clears_on_enter() {
    let t0 = Instant::now();
    let mut state = State::default();
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();

    flow.start(Some("op-zero".into()));
    flow.finish(
        "op-zero",
        RedemptionStatus::RateLimited {
            retry_after_seconds: 0,
        },
        &mut state,
        UNIX_EPOCH,
        t0,
    );
    assert_eq!(
        flow.status(state, t0 + Duration::from_hours(1)),
        Redemption::RateLimited {
            retry_after_seconds: None,
        }
    );
    assert_eq!(flow.poll_rate_limit(state, t0), RateLimitPoll::Inactive);

    flow.start(Some("op-timed".into()));
    flow.finish(
        "op-timed",
        RedemptionStatus::RateLimited {
            retry_after_seconds: 10,
        },
        &mut state,
        UNIX_EPOCH,
        t0,
    );
    assert!(!flow.enter(&mut state, t0 + Duration::from_secs(4)));
    assert_eq!(
        flow.status(state, t0 + Duration::from_secs(4)),
        Redemption::RateLimited {
            retry_after_seconds: NonZeroU32::new(6),
        }
    );
    assert!(flow.enter(&mut state, t0 + Duration::from_secs(10)));
    assert_eq!(
        flow.status(state, t0 + Duration::from_secs(10)),
        Redemption::Ready
    );
    assert_eq!(
        flow.poll_rate_limit(state, t0 + Duration::from_secs(10)),
        RateLimitPoll::Inactive
    );
}

#[test]
fn redemption_focus_targets_follow_mounted_controls_across_lifecycle() {
    let now = Instant::now();
    let mut state = State::default();
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    let mut flow = RedeemFlow::default();

    // Blank editable Redeem targets the code input instead of the disabled submit button.
    assert_eq!(
        state.page.focus_target(flow.can_edit(state)),
        FocusTarget::CodeInput
    );

    // In-flight checking disables both input and button, so focus falls back to the container.
    flow.start(Some("op-1".into()));
    assert_eq!(
        state.page.focus_target(flow.can_edit(state)),
        FocusTarget::Container
    );

    // Recoverable failure re-enables the input and restores focus to it.
    flow.finish(
        "op-1",
        RedemptionStatus::RateLimited {
            retry_after_seconds: 5,
        },
        &mut state,
        UNIX_EPOCH,
        now,
    );
    assert_eq!(
        state.page.focus_target(flow.can_edit(state)),
        FocusTarget::CodeInput
    );

    // Succeeding switches to ActivationComplete whose primary CTA is "Start sharing".
    flow.start(Some("op-2".into()));
    flow.finish(
        "op-2",
        RedemptionStatus::Succeeded {
            plan: SuperSharePlan::LongTerm,
        },
        &mut state,
        UNIX_EPOCH,
        now,
    );
    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));
    assert_eq!(
        state.page.focus_target(flow.can_edit(state)),
        FocusTarget::Primary
    );

    // Already-long-term Redeem disables both input and button, so it also uses Container.
    state.page = Page::Redeem {
        plan: Plan::LongTerm,
    };
    assert_eq!(
        state.page.focus_target(flow.can_edit(state)),
        FocusTarget::Container
    );
}
