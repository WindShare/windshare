use super::{
    CommunityNoticeState, NetworkSettingsState, PausedInlineSetup, SettingsSetupBanner,
    dialog_host::{
        DialogCloseAction, DialogFeedback, TrackedSetup, dialog_close_action, operation_display,
        other_running_for_model, revocation_pending_for,
    },
    relay_removed_toast, settings_paused_pairing, settings_setup_banner, settings_visible_setup,
};
use crate::{localization::Text, model::SharingSetupTarget};
use windshare_host::{
    BlockingReason, Completion, CreationBlock, Failure, Model, Operation, OperationState, Outcome,
    RecoveryAction, RelayOperation, SavedRelay, Setup, SetupContext, SetupRecovery, SetupRequest,
    SetupRequestKind, SetupSettlement, Share, ShareAuthorization, ShareState, StopReason,
};

fn global_context(id: &str) -> SetupContext {
    SetupContext {
        id: id.into(),
        operation_id: String::new(),
        frontend_saved: false,
        relay_url: "https://dead.invalid".into(),
        relay_operation: Some(RelayOperation::AddProfile),
        relay_saved: false,
        relay_removed: false,
        isolated_records: 0,
    }
}

fn failure(message: &str) -> Failure {
    Failure::new("setup_failed", message)
}

#[test]
fn observe_active_setup_adopts_pending_global_setup_before_running_arrives() {
    let mut state = NetworkSettingsState::default();
    let pending_global = Model {
        setup_request: SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: SetupRequestKind::Configure,
        },
        ..Model::default()
    };
    assert_eq!(state.observe_active_setup(&pending_global), Some("setup:1"));
    assert_eq!(state.observe_active_setup(&pending_global), None);

    let failed = Model {
        setup: Setup::Failed {
            context: global_context("setup:1"),
            recovery: Some(SetupRecovery::Restart),
            suggest_access_key: false,
            error: failure("relay unreachable"),
        },
        ..Model::default()
    };
    assert!(settings_visible_setup(&failed).is_none());
    assert!(matches!(
        state.inline_feedback(&failed),
        Some(Err(ref error)) if error.message == "relay unreachable"
    ));

    // A pending global setup that succeeds also surfaces inline completion feedback.
    state.clear_transient();
    let pending_second = Model {
        setup_request: SetupRequest::Pending {
            id: "setup:2".into(),
            operation_id: String::new(),
            kind: SetupRequestKind::Configure,
        },
        ..Model::default()
    };
    assert_eq!(state.observe_active_setup(&pending_second), Some("setup:2"));
    let mut context = global_context("setup:2");
    context.relay_saved = true;
    let mut finished = Model {
        setup: Setup::Finished {
            context,
            revocation_pending: false,
        },
        ..Model::default()
    };
    finished.preferences.relays.push(SavedRelay {
        url: "https://dead.invalid".into(),
        enabled: true,
        console_url: None,
        offered_frontend: None,
    });
    assert!(matches!(
        state.inline_feedback(&finished),
        Some(Ok(Text::RelayConnected))
    ));
}

#[test]
fn observe_active_setup_tracks_only_settings_visible_unfinished_setups() {
    let running_global = Model {
        setup: Setup::Running {
            context: global_context("setup:4"),
            step: windshare_host::SetupStep::Discovering,
        },
        ..Model::default()
    };
    let mut state = NetworkSettingsState::default();
    assert_eq!(state.observe_active_setup(&running_global), Some("setup:4"));
    assert_eq!(state.inline_request_id.as_deref(), Some("setup:4"));

    // Settling an adopted running setup without a local SetupRequest still surfaces feedback.
    let mut finished_ctx = global_context("setup:4");
    finished_ctx.relay_saved = true;
    let mut finished_global = Model {
        setup: Setup::Finished {
            context: finished_ctx,
            revocation_pending: false,
        },
        ..Model::default()
    };
    finished_global.preferences.relays.push(SavedRelay {
        url: "https://dead.invalid".into(),
        enabled: true,
        console_url: None,
        offered_frontend: None,
    });
    assert!(matches!(
        state.inline_feedback(&finished_global),
        Some(Ok(Text::RelayConnected))
    ));

    // Navigating back while a share-scoped setup is pending or running must not adopt it.
    let pending_share = Model {
        setup_request: SetupRequest::Pending {
            id: "setup:5".into(),
            operation_id: "share:1".into(),
            kind: SetupRequestKind::Configure,
        },
        ..Model::default()
    };
    state.clear_transient();
    assert_eq!(state.observe_active_setup(&pending_share), None);
    assert_eq!(state.inline_request_id, None);

    let mut share_context = global_context("setup:5");
    share_context.operation_id = "share:1".into();
    let running_share = Model {
        setup: Setup::Running {
            context: share_context.clone(),
            step: windshare_host::SetupStep::Discovering,
        },
        ..Model::default()
    };
    assert_eq!(state.observe_active_setup(&running_share), None);
    assert_eq!(state.inline_request_id, None);

    // A cancellation-blocking setup is shown inline on settings and stays tracked,
    // without duplicating the error below the banner while still unfinished.
    let cancel_required = Model {
        setup: Setup::Failed {
            context: share_context.clone(),
            recovery: Some(SetupRecovery::Cancel),
            suggest_access_key: false,
            error: failure("settings changed"),
        },
        ..Model::default()
    };
    assert_eq!(
        state.observe_active_setup(&cancel_required),
        Some("setup:5")
    );
    assert_eq!(state.inline_request_id.as_deref(), Some("setup:5"));
    assert!(state.inline_feedback(&cancel_required).is_none());

    // Cancelling the owning share settles the host setup directly to Cancelled;
    // settings must report cancellation instead of a stale failure.
    let cancelled_share = Model {
        setup: Setup::Cancelled {
            context: share_context,
        },
        ..Model::default()
    };
    assert!(matches!(
        state.inline_feedback(&cancelled_share),
        Some(Ok(Text::SetupCancelled))
    ));

    // Already-settled setups must not resurface stale errors on navigation.
    let settled_failure = Model {
        setup: Setup::Failed {
            context: global_context("setup:6"),
            recovery: Some(SetupRecovery::Restart),
            suggest_access_key: false,
            error: failure("stale error"),
        },
        ..Model::default()
    };
    state.clear_transient();
    assert_eq!(state.observe_active_setup(&settled_failure), None);
    assert_eq!(state.inline_request_id, None);
    assert!(state.inline_feedback(&settled_failure).is_none());

    // Local command rejection that never reached Model::setup still renders inline.
    state.inline_request_id = Some("setup:7".into());
    let local_reject = Model {
        setup_request: SetupRequest::Rejected {
            id: "setup:7".into(),
            error: failure("WindShare is closing"),
        },
        ..Model::default()
    };
    assert!(matches!(
        state.inline_feedback(&local_reject),
        Some(Err(ref error)) if error.message == "WindShare is closing"
    ));
}

#[test]
fn relay_removed_toast_fires_once_per_finished_removal_regardless_of_scope() {
    let idle = Model::default();

    let mut global_removed_ctx = global_context("setup:10");
    global_removed_ctx.relay_url.clear();
    global_removed_ctx.relay_operation = None;
    global_removed_ctx.relay_removed = true;
    let global_removed = Model {
        setup: Setup::Finished {
            context: global_removed_ctx,
            revocation_pending: false,
        },
        ..Model::default()
    };
    assert!(matches!(
        relay_removed_toast(&idle, &global_removed),
        Some(Text::RelayRemoved)
    ));
    // Later unrelated snapshots carrying the same finished setup must not re-fire the toast.
    assert!(relay_removed_toast(&global_removed, &global_removed).is_none());

    // Removals triggered from RecoverShare carry a non-empty operation_id and still notify
    // even when consecutive removals coalesce without an intermediate Running snapshot.
    let mut share_removed_ctx = global_context("setup:11");
    share_removed_ctx.operation_id = "share:1".into();
    share_removed_ctx.relay_url.clear();
    share_removed_ctx.relay_operation = None;
    share_removed_ctx.relay_removed = true;
    let share_removed = Model {
        setup: Setup::Finished {
            context: share_removed_ctx,
            revocation_pending: false,
        },
        ..Model::default()
    };
    assert!(matches!(
        relay_removed_toast(&global_removed, &share_removed),
        Some(Text::RelayRemoved)
    ));
    assert!(relay_removed_toast(&share_removed, &share_removed).is_none());

    // Non-removal completions and failed removals must not trigger the removed toast.
    let mut saved_ctx = global_context("setup:12");
    saved_ctx.relay_saved = true;
    let saved = Model {
        setup: Setup::Finished {
            context: saved_ctx,
            revocation_pending: false,
        },
        ..Model::default()
    };
    assert!(relay_removed_toast(&share_removed, &saved).is_none());

    let mut failed_ctx = global_context("setup:13");
    failed_ctx.relay_removed = false;
    let failed = Model {
        setup: Setup::Failed {
            context: failed_ctx,
            recovery: Some(SetupRecovery::Restart),
            suggest_access_key: false,
            error: failure("relay is not saved"),
        },
        ..Model::default()
    };
    assert!(relay_removed_toast(&saved, &failed).is_none());
}

#[test]
fn rejected_setup_keeps_its_failure_while_an_earlier_revocation_is_pending() {
    let revocation = |id| Setup::Failed {
        context: global_context(id),
        recovery: Some(SetupRecovery::Revoke),
        suggest_access_key: false,
        error: failure("offline"),
    };
    let rejected = Failure::new("request_rejected", "application setup limit reached");
    let model = Model {
        setup: revocation("setup:1"),
        setup_request: SetupRequest::Rejected {
            id: "setup:2".into(),
            error: rejected.clone(),
        },
        ..Model::default()
    };
    let feedback = |id: &str| {
        let Some(SetupSettlement::Failed(error)) = model.setup_settlement(id) else {
            panic!("expected failed settlement for {id}");
        };
        let tracked = TrackedSetup::by_id(id.into());
        DialogFeedback::from_failure(&model.setup, tracked, error)
    };

    assert!(matches!(
        feedback("setup:2"),
        DialogFeedback::Failure { error, relay: None } if *error == rejected
    ));
    let DialogFeedback::RevocationPending { setup_id } = feedback("setup:1") else {
        panic!("the original setup must still offer revocation");
    };
    assert!(revocation_pending_for(&model.setup, &setup_id));
    assert!(!revocation_pending_for(&revocation("setup:3"), &setup_id));
    assert!(!revocation_pending_for(
        &Setup::Cancelled {
            context: global_context(&setup_id),
        },
        &setup_id
    ));
}

#[test]
fn paused_pairing_does_not_hide_another_setup_rejection() {
    let mut context = global_context("setup:1");
    context.operation_id = "share:a".into();
    let rejected = failure("request rejected");
    let model = Model {
        setup: Setup::Failed {
            context,
            recovery: Some(SetupRecovery::Continue),
            suggest_access_key: false,
            error: failure("offline"),
        },
        setup_request: SetupRequest::Rejected {
            id: "setup:2".into(),
            error: rejected.clone(),
        },
        ..Model::default()
    };

    assert!(other_running_for_model(&model, "share:b").is_none());
    assert!(model.setup_settlement("setup:1").is_none());
    let Some(SetupSettlement::Failed(error)) = model.setup_settlement("setup:2") else {
        panic!("expected the new request's rejection");
    };
    let relay_b = "https://b.invalid";
    let tracked = TrackedSetup::relay("setup:2".into(), RelayOperation::AddProfile, relay_b.into());
    assert!(matches!(
        DialogFeedback::from_failure(&model.setup, tracked, error),
        DialogFeedback::Failure { error, relay: Some(target) }
            if *error == rejected && target.url == relay_b && target.operation == RelayOperation::AddProfile
    ));
    let settings = NetworkSettingsState {
        inline_request_id: Some("setup:2".into()),
        ..NetworkSettingsState::default()
    };
    assert!(matches!(settings.inline_feedback(&model), Some(Err(error)) if *error == rejected));
}

#[test]
fn blocked_share_dialog_does_not_adopt_another_shares_running_setup() {
    let mut context = global_context("setup:7");
    context.operation_id = "share:a".into();
    let model = Model {
        setup: Setup::Running {
            context,
            step: windshare_host::SetupStep::Discovering,
        },
        setup_request: SetupRequest::Pending {
            id: "setup:7".into(),
            operation_id: "share:a".into(),
            kind: SetupRequestKind::Configure,
        },
        ..Model::default()
    };

    assert!(other_running_for_model(&model, "share:b").is_some());
    assert_eq!(model.in_flight_setup_id("share:b"), None);

    assert!(other_running_for_model(&model, "share:a").is_none());
    assert_eq!(model.in_flight_setup_id("share:a"), Some("setup:7"));

    assert!(other_running_for_model(&model, "").is_none());
    assert_eq!(model.in_flight_setup_id(""), Some("setup:7"));
}

fn operation_with_state(id: &str, state: ShareState) -> Operation {
    Operation {
        id: id.into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(Share {
            operation_id: id.into(),
            created_at_ms: 0,
            selection: None,
            omissions: None,
            state,
        })),
    }
}

fn blocked_state() -> ShareState {
    ShareState::AwaitingConfiguration {
        blocking: CreationBlock {
            reason: BlockingReason::ConfigurationRequired,
            recovery: RecoveryAction::Configure,
            retry_at_ms: None,
        },
        error: None,
    }
}

fn finished_state(outcome: Outcome) -> ShareState {
    ShareState::Finished {
        result: Completion {
            outcome,
            stop_reason: if outcome == Outcome::Cancelled {
                StopReason::Cancelled
            } else {
                StopReason::None
            },
            error: String::new(),
            cleanup_error: String::new(),
        },
        error: None,
        authorization: None,
    }
}

#[test]
fn operation_display_reflects_ended_and_live_states_consistently() {
    let mut model = Model {
        operations: vec![
            Operation {
                id: "op:submitting".into(),
                paths: vec!["notes.txt".into()],
                state: OperationState::Submitting,
            },
            Operation {
                id: "op:rejected".into(),
                paths: vec!["bad.txt".into()],
                state: OperationState::Rejected(failure("bad selection")),
            },
            operation_with_state("op:blocked", blocked_state()),
            operation_with_state(
                "op:sharing",
                ShareState::Sharing {
                    task_id: "task:1".into(),
                    url: "https://example.test/s/1#key".into(),
                    backup_url: None,
                    relay: None,
                },
            ),
            operation_with_state("op:stopping", ShareState::Stopping { task_id: None }),
            operation_with_state("op:finished", finished_state(Outcome::Cancelled)),
        ],
        ..Model::default()
    };

    assert!(operation_display(&model, "").is_none());
    assert!(operation_display(&model, "op:missing").is_none());

    let submitting = operation_display(&model, "op:submitting").unwrap();
    assert!(!submitting.ended && !submitting.live);

    let blocked = operation_display(&model, "op:blocked").unwrap();
    assert!(!blocked.ended && !blocked.live);

    let sharing = operation_display(&model, "op:sharing").unwrap();
    assert!(!sharing.ended && sharing.live);

    let stopping = operation_display(&model, "op:stopping").unwrap();
    assert!(stopping.ended && !stopping.live);

    let rejected = operation_display(&model, "op:rejected").unwrap();
    assert!(rejected.ended && !rejected.live);

    let finished = operation_display(&model, "op:finished").unwrap();
    assert!(finished.ended && !finished.live);

    // Local stop fence marks active operations ended and clears live immediately.
    model.stopping_operations.insert("op:blocked".into());
    model.stopping_operations.insert("op:sharing".into());
    let fenced_blocked = operation_display(&model, "op:blocked").unwrap();
    assert!(fenced_blocked.ended && !fenced_blocked.live);
    let fenced_sharing = operation_display(&model, "op:sharing").unwrap();
    assert!(fenced_sharing.ended && !fenced_sharing.live);
}

#[test]
fn share_scoped_dialog_stays_open_on_setup_cancel_and_closes_when_share_ends() {
    let blocked = Model {
        operations: vec![operation_with_state("op:1", blocked_state())],
        ..Model::default()
    };
    let mut cancelled_ctx = global_context("setup:1");
    cancelled_ctx.operation_id = "op:1".into();
    let setup_cancelled_share_blocked = Model {
        operations: vec![operation_with_state("op:1", blocked_state())],
        setup: Setup::Cancelled {
            context: cancelled_ctx,
        },
        ..Model::default()
    };
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::RecoverShare(1),
            &blocked,
            &setup_cancelled_share_blocked,
            "op:1",
            false,
        ),
        DialogCloseAction::StayOpen
    );

    let preparing = Model {
        operations: vec![operation_with_state(
            "op:1",
            ShareState::Preparing {
                task_id: "task:1".into(),
                error: None,
            },
        )],
        ..Model::default()
    };
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::RecoverShare(1),
            &blocked,
            &preparing,
            "op:1",
            true,
        ),
        DialogCloseAction::CompleteWithToast
    );

    let share_stopping = Model {
        operations: vec![operation_with_state(
            "op:1",
            ShareState::Stopping {
                task_id: Some("task:1".into()),
            },
        )],
        ..Model::default()
    };
    let mut locally_stopping = blocked.clone();
    locally_stopping.stopping_operations.insert("op:1".into());
    for ended_model in [&share_stopping, &locally_stopping] {
        assert_eq!(
            dialog_close_action(
                SharingSetupTarget::RecoverShare(1),
                &blocked,
                ended_model,
                "op:1",
                false,
            ),
            DialogCloseAction::CloseWithoutToast
        );
        assert_eq!(
            dialog_close_action(
                SharingSetupTarget::SwitchRelay(1),
                &blocked,
                ended_model,
                "op:1",
                false,
            ),
            DialogCloseAction::CloseWithoutToast
        );
    }

    let share_cancelled = Model {
        operations: vec![operation_with_state(
            "op:1",
            finished_state(Outcome::Cancelled),
        )],
        ..Model::default()
    };
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::RecoverShare(1),
            &blocked,
            &share_cancelled,
            "op:1",
            false,
        ),
        DialogCloseAction::CloseWithoutToast
    );
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::SwitchRelay(1),
            &blocked,
            &share_cancelled,
            "op:1",
            false,
        ),
        DialogCloseAction::CloseWithoutToast
    );

    // Even if an authorization setup finishes in the same snapshot as a share
    // stopping or failing, closing without a green setup toast exposes the share outcome.
    let awaiting_auth = Model {
        operations: vec![operation_with_state(
            "op:1",
            ShareState::AwaitingAuthorization {
                authorization: ShareAuthorization::SelfHosted {
                    relay_url: "https://relay.example".into(),
                },
            },
        )],
        ..Model::default()
    };
    let mut auth_ctx = global_context("setup:2");
    auth_ctx.operation_id = "op:1".into();
    auth_ctx.relay_operation = Some(RelayOperation::AuthorizeDevice);
    auth_ctx.relay_saved = true;
    for ended_state in [
        ShareState::Stopping {
            task_id: Some("task:1".into()),
        },
        finished_state(Outcome::Failed),
    ] {
        let auth_done_share_ended = Model {
            operations: vec![operation_with_state("op:1", ended_state)],
            setup: Setup::Finished {
                context: auth_ctx.clone(),
                revocation_pending: false,
            },
            ..Model::default()
        };
        assert_eq!(
            dialog_close_action(
                SharingSetupTarget::RecoverShare(1),
                &awaiting_auth,
                &auth_done_share_ended,
                "op:1",
                true,
            ),
            DialogCloseAction::CloseWithoutToast
        );
    }

    // Global Defaults target closes on setup finish and ignores share state.
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::Defaults,
            &blocked,
            &share_cancelled,
            "",
            false,
        ),
        DialogCloseAction::StayOpen
    );
    assert_eq!(
        dialog_close_action(
            SharingSetupTarget::Defaults,
            &blocked,
            &share_cancelled,
            "",
            true,
        ),
        DialogCloseAction::CompleteWithToast
    );
}

#[test]
fn settings_setup_banner_routes_share_scoped_live_setups_and_ignores_ended_paused_pairings() {
    let mut share_ctx = global_context("setup:20");
    share_ctx.operation_id = "share:1".into();
    let live_model = |setup| Model {
        operations: vec![operation_with_state("share:1", blocked_state())],
        setup,
        ..Model::default()
    };
    let ended_model = |setup| Model {
        operations: vec![operation_with_state(
            "share:1",
            finished_state(Outcome::Stopped),
        )],
        setup,
        ..Model::default()
    };

    // Settled or idle states render no banner.
    assert_eq!(settings_setup_banner(&live_model(Setup::Idle)), None);
    assert_eq!(
        settings_setup_banner(&live_model(Setup::Finished {
            context: share_ctx.clone(),
            revocation_pending: false,
        })),
        None
    );
    assert_eq!(
        settings_setup_banner(&live_model(Setup::Cancelled {
            context: share_ctx.clone(),
        })),
        None
    );
    for settled in [
        Some(SetupRecovery::Restart),
        Some(SetupRecovery::Blocked),
        Some(SetupRecovery::Replace),
        Some(SetupRecovery::Revoke),
        Some(SetupRecovery::Unknown),
        None,
    ] {
        let model = live_model(Setup::Failed {
            context: share_ctx.clone(),
            recovery: settled,
            suggest_access_key: false,
            error: failure("settled"),
        });
        assert_eq!(settings_setup_banner(&model), None, "{settled:?}");
    }

    // Global setups and cancellation-blocking live share setups stay inline.
    let global_running = live_model(Setup::Running {
        context: global_context("setup:21"),
        step: windshare_host::SetupStep::Discovering,
    });
    assert_eq!(
        settings_setup_banner(&global_running),
        Some(SettingsSetupBanner::InlineProgress)
    );
    for inline_share in [
        Setup::Cancelling {
            context: share_ctx.clone(),
        },
        Setup::CancelFailed {
            context: share_ctx.clone(),
            error: failure("cancel failed"),
        },
        Setup::Failed {
            context: share_ctx.clone(),
            recovery: Some(SetupRecovery::Cancel),
            suggest_access_key: false,
            error: failure("settings changed"),
        },
        Setup::Failed {
            context: share_ctx.clone(),
            recovery: Some(SetupRecovery::RetryCancel),
            suggest_access_key: false,
            error: failure("retry cancel"),
        },
    ] {
        let model = live_model(inline_share);
        assert_eq!(
            settings_setup_banner(&model),
            Some(SettingsSetupBanner::InlineProgress)
        );
    }

    // Live share-scoped setups that do not require cancellation surface a return
    // card without adopting the setup into Settings' inline feedback.
    let share_running = live_model(Setup::Running {
        context: share_ctx.clone(),
        step: windshare_host::SetupStep::AwaitingApproval {
            retrying: false,
            last_approval_limit: None,
            approval: Box::new(windshare_host::DeviceApproval {
                source: windshare_host::ApprovalSource::New,
                verification_url: "https://relay.example/approve".into(),
                user_code: "ABCD-1234".into(),
                guest_available: false,
                service_login: None,
            }),
        },
    });
    assert!(settings_visible_setup(&share_running).is_none());
    assert_eq!(
        settings_setup_banner(&share_running),
        Some(SettingsSetupBanner::ReturnToShare(&share_ctx))
    );

    let paused_share = live_model(Setup::Failed {
        context: share_ctx.clone(),
        recovery: Some(SetupRecovery::Continue),
        suggest_access_key: false,
        error: failure("interrupted"),
    });
    assert!(settings_visible_setup(&paused_share).is_none());
    assert_eq!(
        settings_setup_banner(&paused_share),
        Some(SettingsSetupBanner::ReturnToShare(&share_ctx))
    );

    // Once the owning share has ended (stopped, finished, or locally fenced),
    // paused pairings clear out of Settings while active cleanup remains inline.
    for recovery in [Some(SetupRecovery::Continue), Some(SetupRecovery::Cancel)] {
        let paused = Setup::Failed {
            context: share_ctx.clone(),
            recovery,
            suggest_access_key: false,
            error: failure("paused"),
        };
        assert_eq!(settings_setup_banner(&ended_model(paused.clone())), None);
        let mut locally_stopping = live_model(paused);
        locally_stopping
            .stopping_operations
            .insert("share:1".into());
        assert_eq!(settings_setup_banner(&locally_stopping), None);
    }

    for active_on_ended in [
        Setup::Cancelling {
            context: share_ctx.clone(),
        },
        Setup::CancelFailed {
            context: share_ctx.clone(),
            error: failure("cancel failed"),
        },
        Setup::Failed {
            context: share_ctx.clone(),
            recovery: Some(SetupRecovery::RetryCancel),
            suggest_access_key: false,
            error: failure("retry cancel"),
        },
        Setup::Running {
            context: share_ctx,
            step: windshare_host::SetupStep::Discovering,
        },
    ] {
        let model = ended_model(active_on_ended);
        assert_eq!(
            settings_setup_banner(&model),
            Some(SettingsSetupBanner::InlineProgress)
        );
    }
}

#[test]
fn community_notice_state_surfaces_initial_latch_and_tracks_dismissal() {
    let mut state = CommunityNoticeState::default();
    assert!(!state.visible());
    assert!(!state.observe(0));
    assert!(!state.visible());

    // A notice latched in the initial host model before ModelCursor attaches
    // still transitions from seen=0 -> 1 and becomes visible.
    assert!(state.observe(1));
    assert!(state.visible());
    assert!(!state.observe(1));

    // Dismissing clears visibility without forgetting the seen counter.
    assert!(state.dismiss());
    assert!(!state.visible());
    assert!(!state.dismiss());
    assert!(!state.observe(1));
    assert!(!state.visible());

    // A subsequent pause cycle (re-enabled then disabled again) increments the
    // host counter and surfaces the notice once more.
    assert!(state.observe(2));
    assert!(state.visible());
}

#[test]
fn settings_inline_feedback_preserves_revocation_pending_over_connection_problem() {
    for (problem, expected_zh) in [
        (
            windshare_host::SetupConnectionProblem::Timeout,
            "已在本机取消配对，远端凭据仍待撤销。",
        ),
        (
            windshare_host::SetupConnectionProblem::ProxyAuth,
            "已在本机取消配对，远端凭据仍待撤销。请检查代理认证方式和账号密码。",
        ),
    ] {
        let mut error = Failure::new(
            Failure::CODE_SETUP_REVOCATION_PENDING,
            "setup cancelled locally, credential revocation still pending: dial failed",
        );
        error.connection_problem = Some(problem);
        let model = Model {
            setup: Setup::Failed {
                context: global_context("setup:1"),
                recovery: Some(SetupRecovery::Revoke),
                suggest_access_key: false,
                error,
            },
            ..Model::default()
        };
        let settings = NetworkSettingsState {
            inline_request_id: Some("setup:1".into()),
            ..NetworkSettingsState::default()
        };
        let Some(Err(feedback_error)) = settings.inline_feedback(&model) else {
            panic!("expected inline failure feedback for {problem:?}");
        };
        let message = crate::localization::Language::SimplifiedChinese
            .setup_failure_message(&model.setup, &feedback_error);
        assert_eq!(message, expected_zh, "problem={problem:?}");
    }
}

#[test]
fn unknown_recovery_config_failure_settles_without_relay_scope_or_cancel_action() {
    let mut config_error = failure("invalid config");
    config_error.config_failure = Some(Box::new(windshare_host::ConfigFailure {
        operation: windshare_host::ConfigAccessOp::Load,
        kind: windshare_host::ConfigFailureKind::InvalidContent,
        origin: windshare_host::ConfigPathOrigin::Default,
        path: None,
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    }));
    let relay_url = "https://relay.example";
    let mut context = global_context("setup:unknown-config");
    context.relay_url = relay_url.into();
    let model = Model {
        setup: Setup::Failed {
            context,
            recovery: Some(SetupRecovery::Unknown),
            suggest_access_key: false,
            error: config_error.clone(),
        },
        ..Model::default()
    };

    assert!(!model.can_cancel_current_setup());
    assert_eq!(model.live_setup(), None);
    assert_eq!(settings_setup_banner(&model), None);
    let Some(SetupSettlement::Failed(settled)) = model.setup_settlement("setup:unknown-config")
    else {
        panic!("expected RecoveryUnknown config failure to settle");
    };
    let tracked = TrackedSetup::relay(
        "setup:unknown-config".into(),
        RelayOperation::AddProfile,
        relay_url.into(),
    );
    assert!(matches!(
        DialogFeedback::from_failure(&model.setup, tracked, settled),
        DialogFeedback::Failure { error, relay: None } if *error == config_error
    ));

    // Non-config RecoveryUnknown errors still settle scoped to the submitted relay.
    let generic_error = failure("disk temporarily busy");
    let mut generic_ctx = global_context("setup:unknown-generic");
    generic_ctx.relay_url = relay_url.into();
    let generic_model = Model {
        setup: Setup::Failed {
            context: generic_ctx,
            recovery: Some(SetupRecovery::Unknown),
            suggest_access_key: false,
            error: generic_error.clone(),
        },
        ..Model::default()
    };
    let Some(SetupSettlement::Failed(settled)) =
        generic_model.setup_settlement("setup:unknown-generic")
    else {
        panic!("expected RecoveryUnknown storage error to settle");
    };
    let tracked = TrackedSetup::relay(
        "setup:unknown-generic".into(),
        RelayOperation::AddProfile,
        relay_url.into(),
    );
    assert!(matches!(
        DialogFeedback::from_failure(&generic_model.setup, tracked, settled),
        DialogFeedback::Failure { error, relay: Some(target) }
            if *error == generic_error
                && target.operation == RelayOperation::AddProfile
                && target.url == relay_url
    ));
}

#[test]
fn settings_paused_pairing_projects_relay_url_and_resume_eligibility() {
    let relay_url = "https://relay.example";
    let mut ctx = global_context("setup:paused");
    ctx.relay_url = relay_url.into();
    let failed = |context: SetupContext, recovery: SetupRecovery| Setup::Failed {
        context,
        recovery: Some(recovery),
        suggest_access_key: false,
        error: failure("paused"),
    };

    for operation in [RelayOperation::AddProfile, RelayOperation::AuthorizeDevice] {
        let mut op_ctx = ctx.clone();
        op_ctx.relay_operation = Some(operation);
        let model = Model {
            setup: failed(op_ctx, SetupRecovery::Continue),
            ..Model::default()
        };
        assert_eq!(
            settings_paused_pairing(&model),
            Some(PausedInlineSetup {
                relay_url,
                resumable_operation: Some(operation),
            })
        );
    }

    let mut no_op_ctx = ctx.clone();
    no_op_ctx.relay_operation = None;
    assert_eq!(
        settings_paused_pairing(&Model {
            setup: failed(no_op_ctx, SetupRecovery::Continue),
            ..Model::default()
        }),
        Some(PausedInlineSetup {
            relay_url,
            resumable_operation: None,
        })
    );

    let mut empty_url_ctx = ctx.clone();
    empty_url_ctx.relay_url.clear();
    assert_eq!(
        settings_paused_pairing(&Model {
            setup: failed(empty_url_ctx, SetupRecovery::Continue),
            ..Model::default()
        }),
        None
    );

    let mut share_ctx = ctx.clone();
    share_ctx.operation_id = "share:1".into();
    for model in [
        Model {
            setup: failed(ctx.clone(), SetupRecovery::Cancel),
            ..Model::default()
        },
        Model {
            operations: vec![operation_with_state("share:1", blocked_state())],
            setup: failed(share_ctx.clone(), SetupRecovery::Cancel),
            ..Model::default()
        },
    ] {
        assert_eq!(
            settings_paused_pairing(&model),
            Some(PausedInlineSetup {
                relay_url,
                resumable_operation: None,
            })
        );
    }

    // Ended share-scoped Cancel, live share-scoped Continue (routed to ReturnToShare),
    // and non-paused states do not project inline paused details.
    for model in [
        Model {
            operations: vec![operation_with_state(
                "share:1",
                finished_state(Outcome::Stopped),
            )],
            setup: failed(share_ctx.clone(), SetupRecovery::Cancel),
            ..Model::default()
        },
        Model {
            operations: vec![operation_with_state("share:1", blocked_state())],
            setup: failed(share_ctx, SetupRecovery::Continue),
            ..Model::default()
        },
        Model {
            setup: Setup::Running {
                context: ctx.clone(),
                step: windshare_host::SetupStep::Discovering,
            },
            ..Model::default()
        },
        Model {
            setup: Setup::Cancelling {
                context: ctx.clone(),
            },
            ..Model::default()
        },
        Model {
            setup: Setup::CancelFailed {
                context: ctx.clone(),
                error: failure("cancel failed"),
            },
            ..Model::default()
        },
        Model {
            setup: failed(ctx.clone(), SetupRecovery::RetryCancel),
            ..Model::default()
        },
        Model {
            setup: failed(ctx, SetupRecovery::Replace),
            ..Model::default()
        },
    ] {
        assert_eq!(settings_paused_pairing(&model), None);
    }
}
