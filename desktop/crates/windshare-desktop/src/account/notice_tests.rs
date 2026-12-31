use super::*;
use crate::model::{ShareAge, ShareContents, ShareSource};
use windshare_host::AccountProfile;
use windshare_ui::{Icon, Tone};

fn account_status(active: bool, state: AccountState, allowance: Allowance) -> AccountStatus {
    AccountStatus {
        profile_review: windshare_host::PendingProfileReview::default(),
        registration_code_revision: 0,
        active,
        state,
        recovery: None,
        selection: windshare_host::AccountSelection::SignedOut,
        username: String::new(),
        profile: AccountProfile::default(),
        pending_email: None,
        allowance,
        remaining_bytes: 0,
        remaining_priority_seconds: 0,
        reset_at: String::new(),
        failure: None,
    }
}

fn share(state: ShareState) -> Share {
    Share {
        id: 1,
        source: ShareSource::Native {
            operation_id: "op-1".into(),
        },
        name: "archive.tar".into(),
        contents: ShareContents::Selected(1),
        size: None,
        age: ShareAge::JUST_NOW,
        tone: Tone::Mint,
        symbol: Icon::File,
        omissions: None,
        state,
    }
}

#[test]
fn transient_background_states_do_not_flash_ambient_notice() {
    let preparing = Some(ActiveShareDemand {
        preparing: true,
        official_auth_wait: false,
    });
    for (state, allowance) in [
        (AccountState::PendingSetup, Allowance::Stale),
        (AccountState::RefreshRequired, Allowance::Stale),
        (AccountState::Refreshing, Allowance::Stale),
        (AccountState::Ready, Allowance::Stale),
        (AccountState::Ready, Allowance::Available),
        (AccountState::Ready, Allowance::PrioritySpent),
    ] {
        let status = account_status(true, state, allowance);
        assert!(
            !should_show_account_notice(&status, AccountNoticeSurface::Ambient, preparing),
            "expected transient or healthy state {state:?}/{allowance:?} to stay silent"
        );
    }
}

#[test]
fn a_scheduled_retry_only_needs_attention_when_authorization_is_blocking() {
    let mut status = account_status(true, AccountState::TemporarilyUnavailable, Allowance::Stale);
    status.recovery = Some(AccountRecovery::WaitForRetry);
    for blocked in [false, true] {
        let demand = ActiveShareDemand {
            preparing: true,
            official_auth_wait: blocked,
        };
        assert_eq!(
            should_show_account_notice(&status, AccountNoticeSurface::Ambient, Some(demand)),
            blocked
        );
    }
}

#[test]
fn authorization_prompts_require_blocked_share_and_yield_to_owning_surfaces() {
    let blocked = Some(ActiveShareDemand {
        preparing: false,
        official_auth_wait: true,
    });
    let live_only = Some(ActiveShareDemand::default());
    let preparing_only = Some(ActiveShareDemand {
        preparing: true,
        official_auth_wait: false,
    });

    for state in [
        AccountState::EmailRequired,
        AccountState::RegistrationRequired,
    ] {
        let status = account_status(true, state, Allowance::Stale);
        assert!(should_show_account_notice(
            &status,
            AccountNoticeSurface::Ambient,
            blocked
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::OfficialAuthorizationCard,
            blocked
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::AccountSettings,
            blocked
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::Ambient,
            live_only
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::Ambient,
            preparing_only
        ));
    }
}

#[test]
fn registering_progress_banner_only_tracks_preparing_shares() {
    let status = account_status(
        true,
        AccountState::Registering {
            registration_permille: 420,
        },
        Allowance::Stale,
    );
    let preparing = Some(ActiveShareDemand {
        preparing: true,
        official_auth_wait: false,
    });
    assert!(should_show_account_notice(
        &status,
        AccountNoticeSurface::Ambient,
        preparing
    ));
    assert!(!should_show_account_notice(
        &status,
        AccountNoticeSurface::Ambient,
        Some(ActiveShareDemand::default())
    ));
    assert!(!should_show_account_notice(
        &status,
        AccountNoticeSurface::AccountSettings,
        preparing
    ));
}

#[test]
fn degraded_and_denied_states_surface_on_ambient_pages_only() {
    let active_live = Some(ActiveShareDemand::default());
    let blocked = Some(ActiveShareDemand {
        preparing: false,
        official_auth_wait: true,
    });
    for (state, allowance) in [
        (AccountState::Ready, Allowance::Spent),
        (AccountState::TemporarilyUnavailable, Allowance::Stale),
        (AccountState::StorageError, Allowance::Stale),
        (AccountState::Denied, Allowance::Stale),
    ] {
        let status = account_status(true, state, allowance);
        assert!(should_show_account_notice(
            &status,
            AccountNoticeSurface::Ambient,
            active_live
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::OfficialAuthorizationCard,
            blocked
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::AccountSettings,
            active_live
        ));
        assert!(!should_show_account_notice(
            &status,
            AccountNoticeSurface::Ambient,
            None
        ));
        let inactive = account_status(false, state, allowance);
        assert!(!should_show_account_notice(
            &inactive,
            AccountNoticeSurface::Ambient,
            active_live
        ));
    }
}

#[test]
fn official_authorization_wait_excludes_self_hosted_and_non_waiting_shares() {
    assert!(is_official_authorization_wait(&share(
        ShareState::AwaitingAuthorization {
            authorization: ShareAuthorization::Official,
            relay_alternatives: None
        },
    )));
    assert!(!is_official_authorization_wait(&share(
        ShareState::AwaitingAuthorization {
            authorization: ShareAuthorization::SelfHosted {
                relay_url: "https://relay.example".into(),
            },
            relay_alternatives: None
        },
    )));
    assert!(!is_official_authorization_wait(&share(
        ShareState::Preparing {
            error: None,
            retry_local: None
        },
    )));
    assert!(!is_official_authorization_wait(&share(
        ShareState::Failed {
            error: None,
            authorization: Some(ShareAuthorization::Official),
        },
    )));
}

#[test]
fn account_status_summary_formats_remaining_allowance_with_compact_floor() {
    const GIB: u64 = 1024 * 1024 * 1024;
    let view_with_remaining = |remaining_bytes| {
        let mut status = account_status(true, AccountState::Ready, Allowance::Available);
        status.remaining_bytes = remaining_bytes;
        AccountView {
            has_usable_allowance: true,
            status,
            storage_path: String::new(),
            reset_local: String::new(),
            nickname_change_local: String::new(),
            retry_local: None,
            operation: None,
            config_failure: None,
        }
    };

    assert_eq!(
        account_status_summary(&view_with_remaining(10 * GIB), Language::English),
        "Relay data left today · 10 GB"
    );
    assert_eq!(
        account_status_summary(&view_with_remaining(10 * GIB - 1), Language::English),
        "Relay data left today · 9.99 GB"
    );
    assert_eq!(
        account_status_summary(
            &view_with_remaining(19 * GIB / 2),
            Language::SimplifiedChinese
        ),
        "今日剩余中转流量 · 9.5 GB"
    );
}
