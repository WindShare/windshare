use super::{
    Activation, Attempt, Confirmation, Entitlement, ExpirationCheck, FocusTarget, MONTH_DURATION,
    Page, Plan, State,
};
use crate::supershare::payments::Payment;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

fn max_system_time() -> SystemTime {
    let mut step = Duration::MAX;
    let mut time = UNIX_EPOCH;
    while step > Duration::ZERO {
        if let Some(next) = time.checked_add(step) {
            time = next;
        }
        step /= 2;
    }
    time
}

#[test]
fn month_after_long_term_preserves_long_term_and_updates_payment() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    state.enable(Plan::LongTerm, Payment::Alipay, start);

    let activation = state.enable(
        Plan::Month,
        Payment::WeChat,
        start + Duration::from_hours(10 * 24),
    );

    assert_eq!(activation.entitlement(), Entitlement::LongTerm);
    assert_eq!(activation.plan(), Plan::LongTerm);
    assert_eq!(activation.payment(), Some(Payment::WeChat));
    assert!(!state.has_deadline());
    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));

    state.enter();
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::LongTerm,
            payment: Some(Payment::WeChat),
        }
    );
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION * 24),
        ExpirationCheck::NoDeadline
    );
    assert!(state.enabled());
}

#[test]
fn month_extends_from_remaining_deadline_when_still_active() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, start);

    let extended = state.enable(
        Plan::Month,
        Payment::Kofi,
        start + Duration::from_hours(10 * 24),
    );

    assert_eq!(
        extended,
        Activation::Purchased {
            entitlement: Entitlement::Month {
                expires: start + MONTH_DURATION * 2,
            },
            payment: Payment::Kofi,
        }
    );
    assert_eq!(state.activation(), Some(extended));
    assert!(state.has_deadline());
}

#[test]
fn month_starts_from_now_when_existing_month_already_expired() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let later = start + MONTH_DURATION + Duration::from_hours(5 * 24);
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, start);

    let renewed = state.enable(Plan::Month, Payment::WeChat, later);

    assert_eq!(
        renewed.entitlement(),
        Entitlement::Month {
            expires: later + MONTH_DURATION,
        }
    );
    assert_eq!(state.activation(), Some(renewed));
}

#[test]
fn long_term_upgrades_active_month_entitlement() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, start);

    let upgraded = state.enable(
        Plan::LongTerm,
        Payment::Kofi,
        start + Duration::from_hours(5 * 24),
    );

    assert_eq!(upgraded.entitlement(), Entitlement::LongTerm);
    assert!(!state.has_deadline());
    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));
}

#[test]
fn month_overflow_promotes_to_long_term_without_panicking() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let max_time = max_system_time();

    let fresh = Activation::extend(None, Plan::Month, Payment::Alipay, max_time);
    assert_eq!(fresh.entitlement(), Entitlement::LongTerm);

    let near_max = Activation::Purchased {
        entitlement: Entitlement::Month {
            expires: max_time - Duration::from_secs(1),
        },
        payment: Payment::Alipay,
    };
    let extended = Activation::extend(Some(near_max), Plan::Month, Payment::WeChat, start);
    assert_eq!(
        extended,
        Activation::Purchased {
            entitlement: Entitlement::LongTerm,
            payment: Payment::WeChat,
        }
    );
}

#[test]
fn redeem_after_purchased_long_term_preserves_purchased_activation() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    let purchased = state.enable(Plan::LongTerm, Payment::Alipay, start);

    let after_month = state.redeem(Plan::Month, start + Duration::from_hours(1));
    assert_eq!(after_month, purchased);
    assert_eq!(state.activation(), Some(purchased));

    state.enter();
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::LongTerm,
            payment: Some(Payment::Alipay),
        }
    );
}

#[test]
fn page_focus_target_avoids_disabled_checkout_confirmation_button() {
    assert_eq!(
        Page::Offer(Plan::LongTerm).focus_target(true),
        FocusTarget::Primary
    );
    assert_eq!(
        Page::Checkout {
            plan: Plan::LongTerm,
            payment: Payment::Alipay,
            confirmation: Confirmation::Ready,
        }
        .focus_target(true),
        FocusTarget::Primary
    );
    assert_eq!(
        Page::Checkout {
            plan: Plan::LongTerm,
            payment: Payment::Alipay,
            confirmation: Confirmation::Checking {
                operation: 1,
                attempt: Attempt::Initial,
            },
        }
        .focus_target(true),
        FocusTarget::Container
    );
    assert_eq!(
        Page::Checkout {
            plan: Plan::LongTerm,
            payment: Payment::Alipay,
            confirmation: Confirmation::Unconfirmed,
        }
        .focus_target(true),
        FocusTarget::Primary
    );
    assert_eq!(
        Page::Enabled {
            plan: Plan::Month,
            payment: None,
        }
        .focus_target(true),
        FocusTarget::Primary
    );
}

#[test]
fn redeemed_activation_starts_sharing_first_and_returns_to_default_checkout_on_reentry() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    let redeemed = state.redeem(Plan::LongTerm, start);

    assert_eq!(state.page, Page::ActivationComplete(Plan::LongTerm));
    assert!(state.can_start_sharing());
    assert!(!state.return_to_checkout(Payment::Alipay));

    state.enter();
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::LongTerm,
            payment: None,
        }
    );
    assert!(!state.can_start_sharing());
    assert!(state.return_to_checkout(Payment::Kofi));
    assert_eq!(
        state.page,
        Page::Checkout {
            plan: Plan::LongTerm,
            payment: Payment::Kofi,
            confirmation: Confirmation::Ready,
        }
    );
    assert_eq!(state.activation(), Some(redeemed));

    state.enter();
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::LongTerm,
            payment: None,
        }
    );
}

#[test]
fn purchased_activation_reentry_returns_to_saved_payment_method() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    let purchased = state.enable(Plan::Month, Payment::WeChat, start);

    assert_eq!(state.page, Page::ActivationComplete(Plan::Month));
    assert!(state.can_start_sharing());
    assert!(!state.return_to_checkout(Payment::Alipay));

    state.enter();
    assert_eq!(
        state.page,
        Page::Enabled {
            plan: Plan::Month,
            payment: Some(Payment::WeChat),
        }
    );
    assert!(!state.can_start_sharing());
    assert!(state.return_to_checkout(Payment::Alipay));
    assert_eq!(
        state.page,
        Page::Checkout {
            plan: Plan::Month,
            payment: Payment::WeChat,
            confirmation: Confirmation::Ready,
        }
    );
    assert_eq!(state.activation(), Some(purchased));
}
