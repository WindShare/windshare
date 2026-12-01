use super::Storage;
use crate::supershare::{
    payments::{Coin, Payment},
    state::{Activation, ExpirationCheck, MONTH_DURATION, Plan, State},
};
use std::{
    fs,
    time::{Duration, UNIX_EPOCH},
};

#[test]
fn long_term_activation_round_trips_every_payment_method() {
    let temp = tempfile::tempdir().unwrap();
    let storage = Storage::at(temp.path().join("supershare"));
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    let mut methods = vec![Payment::Alipay, Payment::WeChat, Payment::Kofi];
    methods.extend(Coin::ALL.into_iter().map(Payment::Crypto));

    for payment in methods {
        let saved = Activation::new(Plan::LongTerm, payment, now);
        storage.save(saved);
        assert_eq!(storage.load(now + MONTH_DURATION * 24), Some(saved));
    }
}

#[test]
fn month_activation_expires_locally_and_clears_file() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let saved = Activation::new(Plan::Month, Payment::Alipay, start);
    storage.save(saved);

    assert_eq!(
        storage.load(start + MONTH_DURATION - Duration::from_secs(1)),
        Some(saved)
    );
    assert_eq!(storage.load(start + MONTH_DURATION), None);
    assert!(!path.exists());
}

#[test]
fn corrupt_or_inconsistent_records_are_ignored() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    for invalid in [
        "v2\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v1\nplan=month\npayment=alipay\nexpires=never\n",
        "v1\nplan=long_term\npayment=alipay\nexpires=1900000000\n",
        "v1\nplan=long_term\npayment=unknown\nexpires=never\n",
        "garbage",
    ] {
        fs::write(&path, invalid).unwrap();
        assert_eq!(
            storage.load(now),
            None,
            "expected rejection for {invalid:?}"
        );
    }
}

#[test]
fn state_expiration_resets_enabled_page_back_to_offer() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    assert!(!state.has_deadline());
    assert_eq!(state.check_expiration(start), ExpirationCheck::NoDeadline);

    state.enable(Plan::Month, Payment::WeChat, start);
    state.enter();
    assert!(state.enabled());
    assert!(state.has_deadline());
    assert_eq!(
        state.check_expiration(start + Duration::from_mins(1)),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION.checked_sub(Duration::from_mins(1)).unwrap(),
        }
    );
    assert_eq!(
        state.check_expiration(start + Duration::from_secs(10)),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION.checked_sub(Duration::from_secs(10)).unwrap(),
        }
    );
    assert!(state.enabled());

    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::Expired
    );
    assert!(!state.enabled());
    assert!(!state.has_deadline());
    assert_eq!(state.page, crate::supershare::state::Page::default());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::NoDeadline
    );
}

#[test]
fn state_expiration_tracks_current_activation_after_renewal_or_upgrade() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, start);

    // Renewing while active extends from the remaining deadline rather than resetting to now.
    let renewal = start + Duration::from_hours(24);
    state.enable(Plan::Month, Payment::WeChat, renewal);
    assert!(state.has_deadline());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION,
        }
    );

    // Upgrading to long-term removes any expiration deadline.
    state.enable(Plan::LongTerm, Payment::Kofi, renewal);
    assert!(!state.has_deadline());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION * 24),
        ExpirationCheck::NoDeadline
    );
    assert!(state.enabled());
}

#[test]
fn month_confirmation_after_long_term_persists_as_long_term() {
    let temp = tempfile::tempdir().unwrap();
    let storage = Storage::at(temp.path().join("supershare"));
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();

    storage.save(state.enable(Plan::LongTerm, Payment::Alipay, start));
    let saved = state.enable(
        Plan::Month,
        Payment::WeChat,
        start + Duration::from_hours(24),
    );
    storage.save(saved);

    assert_eq!(storage.load(start + MONTH_DURATION * 24), Some(saved));
}

#[test]
fn in_memory_storage_is_a_noop() {
    let storage = Storage::in_memory();
    let now = UNIX_EPOCH + Duration::from_hours(500_000);
    storage.save(Activation::new(Plan::LongTerm, Payment::Kofi, now));
    assert_eq!(storage.load(now), None);
    storage.clear();
}
