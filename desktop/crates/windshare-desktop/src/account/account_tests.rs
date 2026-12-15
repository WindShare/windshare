use super::*;
use windshare_host::{AccountFailureCode, AccountProfile, AccountStatus, Allowance};

const RATE_LIMITED: AccountFailureCode = AccountFailureCode::RateLimited {
    retry_after_seconds: None,
};

const UNREACHABLE: AccountFailureCode = AccountFailureCode::AccountServiceUnreachable {
    connection_issue: None,
};

fn account_view(account: &str, state: AccountState) -> AccountView {
    AccountView {
        status: AccountStatus {
            pending_login: None,
            profile_review: windshare_host::PendingProfileReview::default(),
            registration_code_revision: 0,
            active: true,
            state,
            recovery: None,
            selection: if account.is_empty() {
                windshare_host::AccountSelection::SignedOut
            } else {
                windshare_host::AccountSelection::Selected(SelectedDevice {
                    account: account.into(),
                    credential: String::new(),
                })
            },
            username: String::new(),
            profile: AccountProfile::default(),
            pending_email: None,
            allowance: Allowance::Stale,
            remaining_bytes: 0,
            remaining_priority_seconds: 0,
            reset_at: String::new(),
            failure: None,
        },
        storage_path: String::new(),
        reset_local: String::new(),
        nickname_change_local: String::new(),
        retry_local: None,
        operation: None,
        config_failure: None,
    }
}

fn model_with(account: &str, state: AccountState, request: AccountRequest) -> Model {
    Model {
        account: Some(account_view(account, state)),
        account_request: request,
        ..Model::default()
    }
}

#[test]
fn dismissed_registration_surfaces_failure_once_on_account_settings() {
    let pending = model_with(
        "",
        AccountState::Registering {
            registration_permille: 300,
        },
        AccountRequest::Pending {
            id: "account:1".into(),
            action: AccountAction::Register,
        },
    );
    let failed = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:1".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );

    // Dismissing on Share page retains the background registration across General settings.
    let mut state = AccountSettingsState::default();
    assert_eq!(
        state.observe_overlay_dismissed(&pending, false),
        Some("account:1")
    );
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:1".into())
    );
    assert!(state.inline_feedback(&failed).is_none());

    // Passing through General settings after failure must not drop the unseen failure.
    assert_eq!(state.leave_settings(&failed), None);
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:1".into())
    );

    // Entering Official Account settings surfaces the failure once.
    assert_eq!(state.enter_settings(&failed), Some("account:1"));
    assert!(matches!(
        state.inline_feedback(&failed),
        Some(Err(AccountFormError::Command { receipt: ref err, .. })) if err.issue.code == UNREACHABLE
    ));

    // Leaving after viewing clears the settled error so it does not resurface.
    assert_eq!(state.leave_settings(&failed), None);
    assert_eq!(state, AccountSettingsState::Idle);
    assert_eq!(state.enter_settings(&failed), None);
    assert!(state.inline_feedback(&failed).is_none());
}

#[test]
fn inline_registration_survives_navigation_round_trip_while_running() {
    let pending = model_with(
        "",
        AccountState::Registering {
            registration_permille: 640,
        },
        AccountRequest::Pending {
            id: "account:2".into(),
            action: AccountAction::Register,
        },
    );
    let failed = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:2".into(),
            error: AccountFailure::new(RATE_LIMITED),
        },
    );

    let mut state = AccountSettingsState::default();
    state.track_registration(Some("account:2".into()));
    assert_eq!(state.leave_settings(&pending), Some("account:2"));
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:2".into())
    );

    assert_eq!(state.enter_settings(&pending), Some("account:2"));
    assert_eq!(
        state,
        AccountSettingsState::Registration("account:2".into())
    );
    assert!(state.inline_feedback(&pending).is_none());
    assert!(matches!(
        state.inline_feedback(&failed),
        Some(Err(AccountFormError::Command { receipt: ref err, .. })) if err.issue.code == RATE_LIMITED
    ));
}

#[test]
fn non_registration_modal_requests_never_pollute_account_settings() {
    for action in [
        AccountAction::Login,
        AccountAction::Password,
        AccountAction::Nickname,
    ] {
        let pending = model_with(
            "",
            AccountState::RegistrationRequired,
            AccountRequest::Pending {
                id: "account:3".into(),
                action,
            },
        );
        let failed = model_with(
            "",
            AccountState::RegistrationRequired,
            AccountRequest::Failed {
                id: "account:3".into(),
                error: AccountFailure::new(AccountFailureCode::UsernameTaken),
            },
        );

        let mut state = AccountSettingsState::default();
        assert_eq!(state.observe_overlay_dismissed(&pending, true), None);
        assert_eq!(state.observe_overlay_dismissed(&pending, false), None);
        assert_eq!(state.enter_settings(&pending), None);
        assert_eq!(state, AccountSettingsState::Idle);
        assert!(state.inline_feedback(&failed).is_none());
    }
}

#[test]
fn settled_dialog_failure_does_not_resurface_and_preserves_other_overlays() {
    let settled_registration = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:4".into(),
            error: AccountFailure::new(RATE_LIMITED),
        },
    );
    let mut state = AccountSettingsState::default();
    assert_eq!(
        state.observe_overlay_dismissed(&settled_registration, true),
        None
    );
    assert_eq!(state.enter_settings(&settled_registration), None);
    assert!(state.inline_feedback(&settled_registration).is_none());

    // Opening and closing an unrelated overlay (e.g. About) keeps active refresh feedback.
    let failed_refresh = model_with(
        "acct-1",
        AccountState::TemporarilyUnavailable,
        AccountRequest::Failed {
            id: "account:5".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );
    let status = &failed_refresh.account.as_ref().unwrap().status;
    state.track_refresh(Some("account:5".into()), status.selected().unwrap().clone());
    assert_eq!(state.observe_overlay_dismissed(&failed_refresh, true), None);
    assert!(matches!(
        state.inline_feedback(&failed_refresh),
        Some(Err(AccountFormError::Command { receipt: ref err, .. })) if err.issue.code == UNREACHABLE
    ));
}

#[test]
fn feedback_respects_onboarding_versus_active_account_scope() {
    let failed_registration_after_external_login = model_with(
        "acct-cli",
        AccountState::Ready,
        AccountRequest::Failed {
            id: "account:6".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );
    let mut state = AccountSettingsState::BackgroundRegistration("account:6".into());
    assert_eq!(
        state.enter_settings(&failed_registration_after_external_login),
        None
    );
    assert_eq!(state, AccountSettingsState::Idle);

    // Even if already viewing onboarding when an external login lands, registration errors hide.
    let active_registration = AccountSettingsState::Registration("account:6".into());
    assert!(
        active_registration
            .inline_feedback(&failed_registration_after_external_login)
            .is_none()
    );

    // Refresh errors never surface on the onboarding page.
    let refresh_without_account = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:7".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );
    let refresh = AccountSettingsState::Refresh {
        id: "account:7".into(),
        device: SelectedDevice {
            account: "acct-1".into(),
            credential: String::new(),
        },
    };
    assert!(refresh.inline_feedback(&refresh_without_account).is_none());
}

#[test]
fn dialog_page_only_reattaches_to_its_own_pending_action() {
    assert!(AccountPage::Registration.matches_pending_action(AccountAction::Register));
    assert!(!AccountPage::Registration.matches_pending_action(AccountAction::Login));
    assert!(AccountPage::Login.matches_pending_action(AccountAction::Login));
    assert!(!AccountPage::Login.matches_pending_action(AccountAction::Password));
    assert!(AccountPage::Credentials(()).matches_pending_action(AccountAction::Password));
    assert!(AccountPage::Nickname(()).matches_pending_action(AccountAction::Nickname));
    assert!(
        AccountPage::Email(EmailPurpose::Registration, EmailStep::Address)
            .matches_pending_action(AccountAction::Email)
    );
    assert!(
        AccountPage::Email(EmailPurpose::Registration, EmailStep::Code)
            .matches_pending_action(AccountAction::Verify)
    );
    assert!(
        AccountPage::Email(EmailPurpose::Profile(()), EmailStep::Address)
            .matches_pending_action(AccountAction::RequestProfileEmail)
    );
    assert!(
        AccountPage::Email(EmailPurpose::Profile(()), EmailStep::Code)
            .matches_pending_action(AccountAction::ConfirmProfileEmail)
    );
    assert!(!AccountPage::Overview.matches_pending_action(AccountAction::Register));
}

#[test]
fn reopening_registration_modal_consumes_unseen_background_failure_once() {
    let pending = model_with(
        "",
        AccountState::Registering {
            registration_permille: 450,
        },
        AccountRequest::Pending {
            id: "account:10".into(),
            action: AccountAction::Register,
        },
    );
    let failed = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:10".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );

    let mut state = AccountSettingsState::default();
    assert_eq!(
        state.observe_overlay_dismissed(&pending, false),
        Some("account:10")
    );
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:10".into())
    );

    // Reopening the Registration modal from Share surfaces and consumes the unseen failure.
    let handoff = state.prepare_modal(AccountPage::Registration, &failed);
    assert_eq!(
        handoff,
        Some(RegistrationFailureHandoff {
            request_id: "account:10".into(),
            error: AccountFormError::Command {
                id: "account:10".into(),
                receipt: AccountFailure::new(UNREACHABLE)
            },
        })
    );
    assert_eq!(state, AccountSettingsState::Idle);

    // Neither dismissing the modal and visiting Settings nor reopening the modal resurfaces it.
    assert_eq!(state.observe_overlay_dismissed(&failed, false), None);
    assert_eq!(state.enter_settings(&failed), None);
    assert!(state.inline_feedback(&failed).is_none());
    assert_eq!(
        state.prepare_modal(AccountPage::Registration, &failed),
        None
    );
}

#[test]
fn reopening_registration_modal_while_pending_hands_back_to_dialog() {
    let pending = model_with(
        "",
        AccountState::Registering {
            registration_permille: 200,
        },
        AccountRequest::Pending {
            id: "account:11".into(),
            action: AccountAction::Register,
        },
    );

    let mut state = AccountSettingsState::BackgroundRegistration("account:11".into());
    assert_eq!(
        state.prepare_modal(AccountPage::Registration, &pending),
        None
    );
    assert_eq!(state, AccountSettingsState::Idle);

    // Dismissing again while still running resumes background tracking.
    assert_eq!(
        state.observe_overlay_dismissed(&pending, false),
        Some("account:11")
    );
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:11".into())
    );
}

#[test]
fn non_registration_modals_preserve_unseen_background_failure_and_clear_viewed_inline_errors() {
    let failed_registration = model_with(
        "",
        AccountState::RegistrationRequired,
        AccountRequest::Failed {
            id: "account:12".into(),
            error: AccountFailure::new(RATE_LIMITED),
        },
    );

    // An unseen background failure survives opening an unrelated modal until viewed.
    let mut state = AccountSettingsState::BackgroundRegistration("account:12".into());
    assert_eq!(
        state.prepare_modal(AccountPage::Login, &failed_registration),
        None
    );
    assert_eq!(
        state,
        AccountSettingsState::BackgroundRegistration("account:12".into())
    );
    assert_eq!(
        state.enter_settings(&failed_registration),
        Some("account:12")
    );

    // Settled background registration (e.g. advanced to EmailRequired) clears on modal open.
    let email_required = model_with(
        "",
        AccountState::EmailRequired,
        AccountRequest::Succeeded {
            id: "account:13".into(),
            completed: windshare_host::AccountAction::Register,
        },
    );
    let mut state = AccountSettingsState::BackgroundRegistration("account:13".into());
    assert_eq!(
        state.prepare_modal(
            AccountPage::Email(EmailPurpose::Registration, EmailStep::Address),
            &email_required
        ),
        None
    );
    assert_eq!(state, AccountSettingsState::Idle);

    // Already-viewed inline errors on Settings still clear when opening another modal.
    let mut viewed_registration = AccountSettingsState::Registration("account:12".into());
    assert_eq!(
        viewed_registration.prepare_modal(AccountPage::Login, &failed_registration),
        None
    );
    assert_eq!(viewed_registration, AccountSettingsState::Idle);

    let failed_refresh = model_with(
        "acct-1",
        AccountState::TemporarilyUnavailable,
        AccountRequest::Failed {
            id: "account:14".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );
    let mut viewed_refresh = AccountSettingsState::Refresh {
        id: "account:14".into(),
        device: SelectedDevice {
            account: "acct-1".into(),
            credential: String::new(),
        },
    };
    assert_eq!(
        viewed_refresh.prepare_modal(AccountPage::Nickname(()), &failed_refresh),
        None
    );
    assert_eq!(viewed_refresh, AccountSettingsState::Idle);
}

#[test]
fn reopening_registration_modal_drops_background_failure_after_external_login() {
    let external_login = model_with(
        "acct-cli",
        AccountState::Ready,
        AccountRequest::Failed {
            id: "account:15".into(),
            error: AccountFailure::new(UNREACHABLE),
        },
    );
    let mut state = AccountSettingsState::BackgroundRegistration("account:15".into());
    assert_eq!(
        state.prepare_modal(AccountPage::Registration, &external_login),
        None
    );
    assert_eq!(state, AccountSettingsState::Idle);
}

#[test]
fn share_authorization_preserves_both_offers_and_prioritizes_started_registration() {
    use AccountEntry::{Email, PendingLogin, Registration};
    use AccountRecovery::{
        CheckRegistration, EnterEmailCode, RequestEmailCode, ResumeRegistration,
    };

    let mut view = account_view("", AccountState::EmailRequired);
    view.status.pending_login = Some(windshare_host::PendingLogin {
        id: "login-b".into(),
        username: "ben".into(),
        context: LoginContext::SignedOut,
        expires_at: u64::MAX,
    });
    for (recovery, primary, alternative) in [
        (RequestEmailCode, PendingLogin, Email(EmailStep::Address)),
        (EnterEmailCode, Email(EmailStep::Code), PendingLogin),
        (
            CheckRegistration,
            Registration(RegistrationIntent::Check),
            PendingLogin,
        ),
        (
            ResumeRegistration,
            Registration(RegistrationIntent::Finish),
            PendingLogin,
        ),
    ] {
        view.status.recovery = Some(recovery);
        let entries = ShareAccountEntries::for_view(&view);
        assert_eq!(entries.primary, primary);
        assert_eq!(entries.alternative, Some(alternative));
        assert!(primary.available(&view) && alternative.available(&view));
        assert_eq!(AccountEntry::for_account(&view), PendingLogin);
    }
    assert!(!Email(EmailStep::Code).available(&view));

    view.status.state = AccountState::RegistrationRequired;
    view.status.recovery = None;
    let entries = ShareAccountEntries::for_view(&view);
    assert_eq!(entries.primary, PendingLogin);
    assert_eq!(
        entries.alternative,
        Some(Registration(RegistrationIntent::Create))
    );

    view.status.pending_login = None;
    assert!(!PendingLogin.available(&view));
    assert_eq!(
        ShareAccountEntries::for_view(&view).primary,
        Registration(RegistrationIntent::Create)
    );
    assert_eq!(ShareAccountEntries::for_view(&view).alternative, None);
}

#[test]
fn registration_lookup_outlives_feedback_but_not_a_new_delivery() {
    use windshare_host::AccountCommand;
    for action in [AccountAction::Verify, AccountAction::Resume] {
        let mut model = model_with(
            "",
            AccountState::EmailRequired,
            AccountRequest::Pending {
                id: "delivery".into(),
                action,
            },
        );
        let mut state = AccountSettingsState::default();
        state.observe_overlay_dismissed(&model, false);

        let mut failure = AccountFailure::new(UNREACHABLE);
        failure.recovery = Some(AccountRecovery::CheckRegistration);
        model.account_request = AccountRequest::Failed {
            id: "delivery".into(),
            error: failure,
        };
        model.account.as_mut().unwrap().status.recovery = Some(AccountRecovery::CheckRegistration);
        assert_eq!(state.enter_settings(&model), Some("delivery"));
        assert!(state.inline_feedback(&model).is_some());
        state.leave_settings(&model);
        assert!(state.enter_settings(&model).is_none());
        assert!(state.inline_feedback(&model).is_none());

        let view = model.account.as_mut().unwrap();
        for recovery in [
            AccountRecovery::CheckRegistration,
            AccountRecovery::ResumeRegistration,
        ] {
            view.status.recovery = Some(recovery);
            assert_eq!(
                AccountEntry::for_selection(view).page::<()>(),
                AccountPage::Registration
            );
            assert!(can_register_account(view, false));
            assert!(matches!(
                RegistrationIntent::for_view(view).command(),
                AccountCommand::Resume
            ));
        }
        view.status.recovery = Some(AccountRecovery::EnterEmailCode);
        assert!(!can_register_account(view, false));
        assert_eq!(
            AccountEntry::for_selection(view).page::<()>(),
            AccountPage::Email(EmailPurpose::Registration, EmailStep::Code)
        );
        state.track_registration(Some("delivery".into()));
        assert!(state.inline_feedback(&model).is_none());
    }
}

#[test]
fn unresolved_profile_edits_retry_the_read_without_replaying_the_write() {
    use windshare_host::AccountCommand;
    for page in [
        AccountPage::Nickname(()),
        AccountPage::Email(EmailPurpose::Profile(()), EmailStep::Code),
        AccountPage::Email(EmailPurpose::Profile(()), EmailStep::Address),
    ] {
        let mut view = account_view("original", AccountState::Ready);
        view.status.selection = windshare_host::AccountSelection::Selected(SelectedDevice {
            account: "original".into(),
            credential: "device".into(),
        });
        view.status.profile_review.nickname = matches!(page, AccountPage::Nickname(()));
        view.status.profile_review.email = matches!(page, AccountPage::Email(..));
        if matches!(page, AccountPage::Email(_, EmailStep::Code)) {
            view.status.pending_email = serde_json::from_str(
                r#"{"address":"next@example.test","challenge":{"id":"active"}}"#,
            )
            .unwrap();
        }
        let mut review = review::ProfileReview::for_page(page, &view);
        review.reconcile(page, &view);
        assert!(matches!(review.command("original"),
            Some(AccountCommand::RefreshProfile { account_id, credential })
            if account_id == "original" && credential == "device"));
        let mut replacement = view.clone();
        replacement.status.selection = windshare_host::AccountSelection::Selected(SelectedDevice {
            account: "original".into(),
            credential: "new".into(),
        });
        assert!(review.stale(&replacement));
        assert!(review.checked());
        assert!(!review.required());
        assert!(review.command("original").is_none());
        view.status.profile_review = windshare_host::PendingProfileReview::default();
        review.reconcile(page, &view);
        assert!(!review.required());
    }
}
