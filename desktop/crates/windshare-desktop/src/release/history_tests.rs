use super::{CHECK_INTERVAL, History, RETRY_INTERVAL, ReleaseVersion, Status, UPDATE_LIFETIME};
use std::time::Duration;

const CURRENT: ReleaseVersion = ReleaseVersion {
    major: 0,
    minor: 1,
    patch: 9,
};
const NEXT: ReleaseVersion = ReleaseVersion {
    major: 0,
    minor: 2,
    patch: 0,
};

#[test]
fn daily_failure_keeps_the_upgrade_without_extending_its_lifetime() {
    let found = History::Empty.recorded(Some(NEXT), 0);
    let daily = CHECK_INTERVAL.as_secs();
    let deadline = UPDATE_LIFETIME.as_secs();
    let due = found.review(CURRENT, daily);
    assert_eq!(due.check_in, Duration::ZERO);
    assert_eq!(due.status, Status::Available(NEXT));

    let offline = found.recorded(None, daily);
    let retry = offline.review(CURRENT, daily);
    assert_eq!(retry.check_in, RETRY_INTERVAL);
    assert_eq!(retry.status, Status::Available(NEXT));
    assert_eq!(
        retry.expires_in,
        Some(UPDATE_LIFETIME.checked_sub(CHECK_INTERVAL).unwrap())
    );
    let due_again = offline.review(CURRENT, daily + RETRY_INTERVAL.as_secs());
    assert_eq!(due_again.check_in, Duration::ZERO);
    assert_eq!(due_again.status, Status::Available(NEXT));

    let repeated = offline.recorded(None, deadline - 1);
    assert_eq!(
        repeated.review(CURRENT, deadline - 1).expires_in,
        Some(Duration::from_secs(1))
    );
    let expired = repeated.review(CURRENT, deadline);
    assert_eq!(expired.status, Status::Unknown);
    assert_eq!(expired.expires_in, None);
    assert_eq!(
        expired.check_in,
        RETRY_INTERVAL.checked_sub(Duration::from_secs(1)).unwrap()
    );
}

#[test]
fn only_a_fresh_success_can_confirm_the_install_is_current() {
    let found = History::Empty.recorded(Some(NEXT), 0);
    assert_eq!(found.review(NEXT, 0).status, Status::UpToDate);
    assert_eq!(
        found.review(NEXT, CHECK_INTERVAL.as_secs()).status,
        Status::Unknown
    );
    let failed = found.recorded(None, 1);
    assert_eq!(failed.review(NEXT, 1).status, Status::Unknown);
    let withdrawn = failed.recorded(Some(CURRENT), 2);
    assert_eq!(withdrawn.review(CURRENT, 2).status, Status::UpToDate);
    assert_eq!(withdrawn.review(NEXT, 2).status, Status::UpToDate);
    assert_eq!(withdrawn.review(CURRENT, 2).check_in, CHECK_INTERVAL);
    assert_eq!(
        withdrawn.recorded(None, 3).review(CURRENT, 3).status,
        Status::Unknown
    );
}

#[test]
fn a_failed_first_check_throttles_retries_but_cannot_claim_success() {
    let failed = History::Empty.recorded(None, 10);
    let recent = failed.review(CURRENT, 12);
    assert_eq!(recent.status, Status::Unknown);
    assert_eq!(
        recent.check_in,
        RETRY_INTERVAL.checked_sub(Duration::from_secs(2)).unwrap()
    );
    assert_eq!(recent.expires_in, None);
}

#[test]
fn future_attempts_neither_advertise_updates_nor_delay_a_fresh_check() {
    let found = History::Empty.recorded(Some(NEXT), 10);
    for history in [found, found.recorded(None, 11)] {
        let review = history.review(CURRENT, 9);
        assert_eq!(review.status, Status::Unknown);
        assert_eq!(review.check_in, Duration::ZERO);
    }
}

#[test]
fn expiry_never_triggers_a_network_request_when_opted_out() {
    use super::{Automatic, Wake};
    let startup = Duration::from_secs(15);
    let empty = History::Empty.review(CURRENT, 0);
    assert_eq!(empty.next_wake(Automatic::Disabled, startup), None);
    assert_eq!(
        empty.next_wake(Automatic::Enabled, startup),
        Some((startup, Wake::Check))
    );

    let found = History::Empty.recorded(Some(NEXT), 0);
    let cached = found.review(CURRENT, 0);
    assert_eq!(
        cached.next_wake(Automatic::Disabled, startup),
        Some((UPDATE_LIFETIME, Wake::Expire))
    );
    assert_eq!(
        cached.next_wake(Automatic::Enabled, startup),
        Some((CHECK_INTERVAL, Wake::Check))
    );

    let last_second = UPDATE_LIFETIME.as_secs() - 1;
    let offline = found
        .recorded(None, last_second)
        .review(CURRENT, last_second);
    for choice in [Automatic::Enabled, Automatic::Disabled] {
        assert_eq!(
            offline.next_wake(choice, startup),
            Some((Duration::from_secs(1), Wake::Expire))
        );
    }
}
