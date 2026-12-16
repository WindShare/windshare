#[test]
fn account_storage_error_deserializes_and_disables_profile_edits() {
    let view: crate::AccountView = serde_json::from_value(serde_json::json!({
        "status": {
            "active": true,
            "state": "storage_error",
            "selection": "unknown",
            "allowance": "stale",
            "remaining_bytes": 0,
            "remaining_priority_seconds": 0,
            "failure": {"code": "account_storage_error", "storage": {"kind": "invalid_contents"}}
        }
    }))
    .unwrap();
    assert_eq!(view.status.state, crate::AccountState::StorageError);
    assert_eq!(
        view.status
            .failure
            .as_ref()
            .and_then(|failure| failure.storage),
        Some(crate::AccountStorageFailure::InvalidContents)
    );
    assert!(!view.can_edit_profile());
}

#[test]
fn only_a_retired_login_past_its_deadline_reports_expiry() {
    use std::time::{Duration, SystemTime};

    let mut original: crate::AccountView = serde_json::from_value(serde_json::json!({
        "status": {
            "active": true, "state": "ready", "allowance": "available",
            "selection": "selected", "account": "account-a", "credential": "device-a",
            "remaining_bytes": 42, "remaining_priority_seconds": 1,
            "pending_login": {
                "id": "device-b", "username": "alice",
                "context": "share_ready", "expires_at": 100
            }
        }
    }))
    .unwrap();
    let deadline = SystemTime::UNIX_EPOCH + Duration::from_secs(100);
    let mut current = original.clone();
    assert!(current.expired_login_since(&original, deadline).is_none());
    let retired = current.status.pending_login.take().unwrap();
    assert_eq!(retired.context, crate::LoginContext::ShareReady);
    assert!(
        current
            .expired_login_since(&original, deadline - Duration::from_secs(1))
            .is_none()
    );
    assert_eq!(
        current.expired_login_since(&original, deadline),
        Some(&retired)
    );

    // The engine withdraws the finish action in the same update as expiry.
    let mut login = engine_receipts().remove("login").unwrap();
    original.operation = Some(super::AccountOperation {
        id: "login".into(),
        outcome: crate::AccountOutcome::Failed {
            error: login.clone(),
        },
    });
    login.recovery = None;
    current.operation = Some(super::AccountOperation {
        id: "login".into(),
        outcome: crate::AccountOutcome::Failed { error: login },
    });
    assert_eq!(
        current.expired_login_since(&original, deadline),
        Some(&retired)
    );

    let super::AccountSelection::Selected(device) = &mut current.status.selection else {
        panic!("missing selected device")
    };
    device.credential = "another-device".into();
    assert!(current.expired_login_since(&original, deadline).is_none());
    current
        .status
        .selection
        .clone_from(&original.status.selection);
    current.operation = Some(super::AccountOperation {
        id: "cancel".into(),
        outcome: crate::AccountOutcome::Succeeded {
            completed: crate::AccountAction::CancelLogin,
        },
    });
    assert!(current.expired_login_since(&original, deadline).is_none());
}

#[test]
fn allowance_reset_local_requires_ready_non_stale_allowance() {
    let cases = [
        (
            "ready",
            "available",
            "2026-11-21 08:00 CST",
            Some("2026-11-21 08:00 CST"),
        ),
        (
            "ready",
            "spent",
            "2026-11-21 08:00 CST",
            Some("2026-11-21 08:00 CST"),
        ),
        (
            "ready",
            "priority_spent",
            "2026-11-21 08:00 CST",
            Some("2026-11-21 08:00 CST"),
        ),
        ("ready", "stale", "2026-11-21 08:00 CST", None),
        ("ready", "available", "", None),
        (
            "refresh_required",
            "available",
            "2026-11-21 08:00 CST",
            None,
        ),
        (
            "temporarily_unavailable",
            "available",
            "2026-11-21 08:00 CST",
            None,
        ),
    ];
    for (state, allowance, reset_local, expected) in cases {
        let view: crate::AccountView = serde_json::from_value(serde_json::json!({
            "status": {
                "active": true,
                "state": state,
                "selection": "selected", "account": "acct-1", "credential":"device",
                "allowance": allowance,
                "remaining_bytes": 0,
                "remaining_priority_seconds": 0
            },
            "reset_local": reset_local
        }))
        .unwrap();
        assert_eq!(
            view.allowance_reset_local(),
            expected,
            "state={state} allowance={allowance} reset_local={reset_local:?}"
        );
    }
}

#[test]
fn host_rejections_use_only_known_control_codes_and_structured_configuration() {
    use super::AccountSubmissionError as Rejection;

    for (code, expected) in [
        ("account_operation_busy", Rejection::OperationBusy),
        ("invalid_account_request", Rejection::InvalidRequest),
        ("request_too_large", Rejection::RequestTooLarge),
        (
            "account_operation_id_conflict",
            Rejection::OperationIdConflict,
        ),
        ("account_operation_limit", Rejection::OperationLimit),
        ("account_not_configured", Rejection::NotConfigured),
        ("host_closing", Rejection::Closing),
        ("rate_limited", Rejection::Other),
        ("unknown", Rejection::Other),
    ] {
        let error = crate::Failure::new(code, "private details");
        assert_eq!(Rejection::from(error), expected, "{code}");
    }
    let config = serde_json::from_value(serde_json::json!({"kind": "empty_env_path"})).unwrap();
    let mut error = crate::Failure::new("request_rejected", "private details");
    error.config_failure = Some(Box::new(config));
    assert!(
        matches!(Rejection::from(error), Rejection::Configuration(config)
        if config.kind == crate::ConfigFailureKind::EmptyEnvPath)
    );
}

fn engine_receipts() -> std::collections::HashMap<String, super::AccountFailure> {
    serde_json::from_str(include_str!(
        "../../../../testdata/network/account-failures.json"
    ))
    .unwrap()
}

#[test]
fn engine_receipts_preserve_the_outcome_and_recovery_context() {
    use super::{
        AccountAction as Action, AccountAttempt as Attempt, AccountFailure,
        AccountFailureCode as Code, AccountRecovery as Recovery, AccountStorageFailure as Storage,
    };
    let receipts = engine_receipts();
    for (key, operation) in [
        ("password", Action::Password),
        ("revoke", Action::RevokeCurrent),
        ("nickname", Action::Nickname),
        ("profile_email", Action::ConfirmProfileEmail),
        ("email_delivery", Action::Email),
        ("login", Action::Login),
        ("complete_login", Action::CompleteLogin),
        ("registration", Action::Register),
    ] {
        let receipt = &receipts[key];
        assert_eq!(receipt.attempt, Some(Attempt::Confirmed(operation)));
        assert_eq!(receipt.issue.storage, Some(Storage::DiskFull));
        assert_eq!(receipt.issue.code, Code::AccountStorageError);
    }
    for (name, action) in [
        ("password_revoked", Recovery::UseNewPassword),
        ("revoked_edit", Recovery::SignInAgain),
        ("revoked_after_restart", Recovery::SignInIfConfigured),
        ("clock", Recovery::UseNewPassword),
        ("email_delivery", Recovery::UseSessionCode),
        ("registration", Recovery::ResumeRegistration),
        ("login", Recovery::FinishLogin),
        ("complete_login", Recovery::FinishLogin),
        ("refusal", Recovery::SignInAgain),
        ("switched", Recovery::CheckAccount),
        ("http", Recovery::RetryLater),
    ] {
        assert_eq!(receipts[name].recovery, Some(action));
    }
    assert!(receipts["password_revoked"].offers_login());
    assert!(receipts["password_revoked"].ends_edit());
    assert_eq!(
        receipts["nickname"].effect,
        Some(super::AccountEffect::Applied)
    );
    assert_eq!(receipts["password"].recovery, None);
    assert!(!receipts["password"].offers_login());
    assert!(receipts["revoked_edit"].offers_login());
    assert!(!receipts["revoked_after_restart"].offers_login());
    assert!(!receipts["switched"].offers_login());
    let refused = &receipts["refusal"];
    assert_eq!(refused.attempt, Some(Attempt::Rejected(Action::Refresh)));
    assert_eq!(refused.issue.code, Code::CredentialRevoked);
    assert_eq!(refused.issue.storage, Some(Storage::DiskFull));
    assert_eq!(receipts["switched"].issue.code, Code::NicknameCooldown);
    assert!(receipts["switched"].ends_edit());
    assert!(!AccountFailure::new(Code::NicknameCooldown).ends_edit());
    assert!(receipts["password"].ends_edit());
}

#[test]
fn login_publication_separates_activation_from_durability() {
    use super::{AccountRecovery as Recovery, AccountStorageFailure as Storage};
    let receipts = engine_receipts();
    let published = &receipts["login_published"];
    assert_eq!(published.issue.storage, Some(Storage::DurabilityUncertain));
    assert_eq!(published.effect, Some(super::AccountEffect::Applied));
    assert_eq!(published.recovery, None);
    assert!(published.ends_edit());
    let unknown = &receipts["login_unconfirmed"];
    assert_eq!(unknown.issue.storage, Some(Storage::CommitUnknown));
    assert_eq!(unknown.effect, None);
    assert_eq!(unknown.recovery, Some(Recovery::CheckAccount));
    assert!(unknown.ends_edit());
}

#[test]
fn pending_and_superseded_actions_preserve_their_recovery_scope() {
    use super::{
        AccountAction as Action, AccountAttempt as Attempt, AccountFailureCode as Code,
        AccountRecovery as Recovery,
    };
    let receipts = engine_receipts();
    for name in ["login", "complete_login"] {
        assert_eq!(
            receipts[name].effect,
            Some(super::AccountEffect::AwaitingSave)
        );
    }
    for (name, action) in [
        ("stale_cancel", Action::CancelLogin),
        ("stale_profile", Action::RefreshProfile),
    ] {
        let receipt = &receipts[name];
        assert_eq!(receipt.attempt, Some(Attempt::NotSubmitted(action)));
        assert_eq!(receipt.issue.code, Code::AccountChanged);
        assert!(receipt.issue.selection_changed);
        assert_eq!(receipt.recovery, Some(Recovery::CheckAccount));
        assert_eq!(receipt.effect, None);
    }
}

#[test]
fn profile_refusal_preserves_the_original_edit_outcome() {
    use super::{
        AccountAction as Action, AccountAttempt as Attempt, AccountFailureCode as Code,
        AccountStorageFailure as Storage,
    };
    let receipts = engine_receipts();
    let unresolved = &receipts["profile_check_revoked"];
    assert_eq!(
        unresolved.attempt,
        Some(Attempt::Unconfirmed(Action::Nickname))
    );
    assert_eq!(unresolved.issue.code, Code::CredentialRevoked);
    assert_eq!(unresolved.effect, None);
    assert!(unresolved.offers_login());
    assert!(unresolved.ends_edit());
    assert_eq!(
        receipts["revoked_edit"].issue.storage,
        Some(Storage::DiskFull)
    );
    assert_eq!(
        receipts["revoked_edit"].attempt,
        Some(Attempt::Rejected(Action::Nickname))
    );
}

#[test]
fn only_a_still_valid_code_can_be_entered_again() {
    use super::{
        AccountAction, AccountAttempt, AccountFailureCode as Code, AccountRecovery as Recovery,
    };
    let receipts = engine_receipts();
    for (name, code, next) in [
        (
            "mistyped_code",
            Code::EmailCodeIncorrect,
            Recovery::EnterEmailCode,
        ),
        (
            "retired_code",
            Code::EmailCodeRejected,
            Recovery::RequestEmailCode,
        ),
    ] {
        let receipt = &receipts[name];
        assert_eq!(
            receipt.attempt,
            Some(AccountAttempt::Rejected(AccountAction::Verify))
        );
        assert_eq!(receipt.issue.code, code);
        assert_eq!(receipt.recovery, Some(next));
    }
}

#[test]
fn rate_limit_wait_is_payload_not_a_distinct_cause() {
    use super::{AccountAction, AccountAttempt, AccountFailureCode, AccountRecovery};
    use std::num::NonZeroU64;

    let receipts = engine_receipts();
    let limited = &receipts["email_limit"];
    assert_eq!(
        limited.attempt,
        Some(AccountAttempt::Rejected(AccountAction::Email))
    );
    assert_eq!(limited.recovery, Some(AccountRecovery::RetryLater));
    assert_eq!(
        limited.issue.code,
        AccountFailureCode::RateLimited {
            retry_after_seconds: NonZeroU64::new(600),
        }
    );
    let scheduled = &receipts["refresh_scheduled"];
    assert_eq!(scheduled.issue, limited.issue);
    assert_eq!(
        scheduled.attempt,
        Some(AccountAttempt::Rejected(AccountAction::Refresh))
    );
    assert_eq!(scheduled.recovery, Some(AccountRecovery::WaitForRetry));

    let mut later = limited.issue;
    later.code = AccountFailureCode::RateLimited {
        retry_after_seconds: NonZeroU64::new(599),
    };
    assert_ne!(limited.issue, later);
    assert!(limited.issue.same_cause(later));
    later.selection_changed = true;
    assert!(!limited.issue.same_cause(later));
    assert!(
        !limited
            .issue
            .same_cause(engine_receipts()["switched"].issue)
    );
}

#[test]
fn lost_replies_preserve_the_original_operation_and_limit_recovery_to_its_target() {
    use super::{
        AccountAction as Action, AccountAttempt as Attempt, AccountConnectionIssue as Connection,
        AccountFailureCode as Code, AccountRecovery as Recovery, AccountResponseIssue as Response,
    };
    let receipts = engine_receipts();
    for (name, operation, next) in [
        (
            "nickname_reply_lost",
            Action::Nickname,
            Recovery::CheckChange,
        ),
        (
            "profile_delivery_reply_lost",
            Action::RequestProfileEmail,
            Recovery::CheckDelivery,
        ),
        (
            "register_reply_lost",
            Action::Register,
            Recovery::CheckRegistration,
        ),
        ("reply_lost", Action::RevokeCurrent, Recovery::CheckDevice),
        (
            "sibling_reply_lost",
            Action::Revoke,
            Recovery::RetryRevocation,
        ),
        (
            "verify_reply_lost",
            Action::Verify,
            Recovery::CheckRegistration,
        ),
        (
            "resume_reply_lost",
            Action::Resume,
            Recovery::CheckRegistration,
        ),
    ] {
        let receipt = &receipts[name];
        assert_eq!(
            receipt.attempt,
            Some(Attempt::Unconfirmed(operation)),
            "{name}"
        );
        assert_eq!(receipt.recovery, Some(next), "{name}");
        assert_eq!(
            receipt.issue.code,
            Code::AccountServiceUnreachable {
                connection_issue: Some(Connection::Timeout)
            },
            "{name}"
        );
        assert_eq!(
            receipt.offers_registration_lookup(),
            next == Recovery::CheckRegistration
        );
    }
    let mut stale = receipts["verify_reply_lost"].clone();
    stale.issue.selection_changed = true;
    assert!(!stale.offers_registration_lookup());
    assert_eq!(
        receipts["dns"].attempt,
        Some(Attempt::NotSubmitted(Action::RevokeCurrent))
    );
    assert_eq!(
        receipts["dns"].issue.code,
        Code::AccountServiceUnreachable {
            connection_issue: Some(Connection::Dns)
        }
    );
    assert_eq!(
        receipts["http"].issue.code,
        Code::AccountServiceResponse {
            http_status: Some(503),
            response_issue: None
        }
    );
    assert_eq!(
        receipts["clock"].attempt,
        Some(Attempt::Unconfirmed(Action::Password))
    );
    assert_eq!(
        receipts["clock"].issue.code,
        Code::AccountServiceResponse {
            http_status: None,
            response_issue: Some(Response::Expired)
        }
    );
}

#[test]
fn published_deliveries_and_registrations_keep_their_confirmed_effects() {
    use super::{AccountAction, AccountAttempt};
    let receipts = engine_receipts();
    for name in ["email_delivery", "email_published"] {
        assert_eq!(
            receipts[name].email_continuation(),
            Some(AccountAction::Verify)
        );
    }
    assert_eq!(receipts["mistyped_code"].email_continuation(), None);
    let mut active: super::AccountStatus = serde_json::from_value(serde_json::json!({
        "selection": "selected", "state": "ready", "account": "alice", "credential": "device",
        "active": true, "allowance": "available", "remaining_bytes": 42, "remaining_priority_seconds": 1
    })).unwrap();
    assert!(!receipts["registration"].belongs_to_registration(&active));
    assert!(!receipts["login_published"].belongs_to_registration(&active));
    let mut applied = receipts["registration_published"].clone();
    assert!(applied.belongs_to_registration(&active));
    for action in [AccountAction::Register, AccountAction::Resume] {
        applied.attempt = Some(AccountAttempt::Confirmed(action));
        assert!(applied.belongs_to_registration(&active));
    }
    applied.issue.selection_changed = true;
    assert!(!applied.belongs_to_registration(&active));
    active.selection = super::AccountSelection::SignedOut;
    assert!(!applied.belongs_to_registration(&active));
}

#[test]
fn email_readback_preserves_drafts_and_returns_expired_codes_to_the_address_step() {
    use super::AccountAction::{ConfirmProfileEmail, Email, RequestProfileEmail, Verify};
    use super::AccountAttempt::{Confirmed, NotSubmitted};
    use super::AccountRecovery::{CheckAccount, EnterEmailCode, RequestEmailCode, UseSessionCode};
    use super::AccountStorageFailure::{CommitUnknown, DurabilityUncertain, WriteFailed};

    let receipts = engine_receipts();
    let checkpoint = &receipts["email_checkpoint"];
    assert_eq!(checkpoint.attempt, Some(NotSubmitted(Email)));
    for (request, verify) in [(Email, Verify), (RequestProfileEmail, ConfirmProfileEmail)] {
        for (attempt, with_code) in [
            (NotSubmitted(request), request),
            (Confirmed(request), verify),
            (NotSubmitted(verify), verify),
        ] {
            let mut receipt = checkpoint.clone();
            receipt.attempt = Some(attempt);
            receipt.issue.storage = Some(CommitUnknown);
            receipt.recovery = Some(CheckAccount);
            assert!(receipt.ends_edit());
            assert_eq!(receipt.email_continuation(), None);

            for (storage, advice, next) in [
                (WriteFailed, UseSessionCode, with_code),
                (DurabilityUncertain, EnterEmailCode, with_code),
                (WriteFailed, RequestEmailCode, request),
                (DurabilityUncertain, RequestEmailCode, request),
            ] {
                let mut resolved = receipt.clone();
                resolved.issue.storage = Some(storage);
                resolved.recovery = Some(advice);
                assert_eq!(
                    resolved.email_continuation(),
                    Some(next),
                    "{attempt:?} {advice:?}"
                );
                resolved.issue.selection_changed = true;
                assert_eq!(resolved.email_continuation(), None);
            }
        }
    }
}

#[test]
fn live_feedback_is_scoped_to_the_completed_request() {
    let receipts = engine_receipts();
    let delivered = &receipts["email_published"];
    let mut expired = delivered.clone();
    expired.recovery = Some(super::AccountRecovery::RequestEmailCode);
    let mut view: super::AccountView = serde_json::from_value(serde_json::json!({
        "status": {
            "selection": "signed_out", "state": "email_required", "active": false, "allowance": "stale",
            "remaining_bytes": 0, "remaining_priority_seconds": 0
        }
    }))
    .unwrap();
    view.operation = Some(super::AccountOperation {
        id: "delivery".into(),
        outcome: crate::AccountOutcome::Failed {
            error: expired.clone(),
        },
    });
    assert_eq!(view.command_feedback("delivery", delivered), Some(&expired));
    assert!(view.command_feedback("other", delivered).is_none());
    assert_eq!(
        delivered.email_continuation(),
        Some(super::AccountAction::Verify)
    );
    let incorrect = &receipts["mistyped_code"];
    let retired = &receipts["superseded_code"];
    view.operation = Some(super::AccountOperation {
        id: "verify".into(),
        outcome: crate::AccountOutcome::Failed {
            error: retired.clone(),
        },
    });
    assert!(view.command_feedback("verify", incorrect).is_none());
    assert!(view.command_feedback("verify", retired).is_none());
    view.operation = None;
    assert!(view.command_feedback("verify", retired).is_none());
    let warning = &receipts["registration_published"];
    assert_eq!(view.command_feedback("verify", warning), Some(warning));
}
