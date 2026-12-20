use super::*;
use windshare_activation::{EntrySource, IntentValidationError, ShareIntent};

fn controller() -> (Controller, mpsc::Receiver<Command>) {
    let (commands, receiver) = mpsc::sync_channel(COMMAND_QUEUE_CAPACITY);
    let (updates, receiver_updates) = async_channel::bounded(1);
    (
        Controller {
            shared: Arc::new(Shared {
                model: Mutex::new(Arc::new(Model::default())),
                endpoint: Mutex::new(None),
                closing: AtomicBool::new(false),
                account_view_visible: AtomicBool::new(false),
                updates,
                wake: polling::Poller::new().unwrap(),
            }),
            commands,
            sequence: Arc::new(AtomicU64::new(0)),
            worker: Arc::new(Mutex::new(None)),
            updates: receiver_updates,
        },
        receiver,
    )
}

fn intent(name: &str) -> ShareIntent {
    ShareIntent::new(
        EntrySource::FileManager,
        vec![std::env::current_dir().unwrap().join(name)],
    )
}

#[test]
fn selections_are_owned_before_the_host_can_reply() {
    let (controller, receiver) = controller();
    let first = controller.create(intent("file.txt")).unwrap();
    let second = controller.create(intent("folder")).unwrap();
    assert_ne!(first, second);
    let model = controller.model();
    assert_eq!(model.operations.len(), 2);
    assert!(
        model
            .operations
            .iter()
            .all(|op| matches!(op.state, OperationState::Submitting))
    );
    for id in [first, second] {
        let Command::Create { operation_id, .. } = receiver.try_recv().unwrap() else {
            panic!("create command");
        };
        assert_eq!(operation_id, id);
    }
}

#[test]
fn retries_find_the_owned_operation_and_conflicting_content_is_rejected() {
    let (controller, receiver) = controller();
    let first = intent("file.txt");
    let id = controller.create(first.clone()).unwrap();
    assert_eq!(id, controller.create(first.clone()).unwrap());
    let mut conflict = first;
    conflict.roots = intent("different.txt").roots;
    assert_eq!(
        controller.create(conflict),
        Err(AdmissionError::IntentConflict)
    );
    assert_eq!(controller.model().operations.len(), 1);
    assert!(receiver.try_recv().is_ok());
    assert!(receiver.try_recv().is_err());
}

#[test]
fn invalid_selections_never_own_an_operation_or_disturb_the_model() {
    let (controller, receiver) = controller();
    let base = std::env::current_dir().unwrap();
    let long_paths = (0..2048)
        .map(|index| base.join(format!("{index}/{}", "long-path".repeat(20))))
        .collect();
    let too_many = vec![base.join("a"); windshare_activation::MAX_SELECTED_ROOTS + 1];
    let before = controller.model();
    for (paths, cause) in [
        (long_paths, SelectionError::RequestTooLarge),
        (
            too_many,
            SelectionError::Intent(IntentValidationError::TooManyRoots),
        ),
        (
            Vec::new(),
            SelectionError::Intent(IntentValidationError::Empty),
        ),
        (
            vec!["relative".into()],
            SelectionError::Intent(IntentValidationError::RelativePath),
        ),
    ] {
        assert_eq!(
            controller.create(ShareIntent::new(EntrySource::Drop, paths)),
            Err(AdmissionError::InvalidSelection(cause))
        );
    }
    assert!(Arc::ptr_eq(&before, &controller.model()));
    assert!(controller.updates.is_empty());
    assert!(receiver.try_recv().is_err());
}

#[test]
fn non_unicode_paths_are_rejected_without_lossy_conversion() {
    use std::ffi::OsString;
    #[cfg(windows)]
    let name = {
        use std::os::windows::ffi::OsStringExt;
        OsString::from_wide(&[0xd800])
    };
    #[cfg(unix)]
    let name = {
        use std::os::unix::ffi::OsStringExt;
        OsString::from_vec(vec![0xff])
    };
    let (controller, receiver) = controller();
    let path = std::env::current_dir().unwrap().join(name);
    assert_eq!(
        controller.create(ShareIntent::new(EntrySource::FileManager, vec![path])),
        Err(AdmissionError::InvalidSelection(
            SelectionError::NonUnicodePath
        ))
    );
    assert_eq!(controller.model().operations.len(), 0);
    assert!(receiver.try_recv().is_err());
}

#[test]
fn committed_shutdown_rejects_new_work_and_retries() {
    let (controller, receiver) = controller();
    let first = intent("file");
    let first_id = controller.create(first.clone()).unwrap();
    receiver.try_recv().unwrap();
    controller.begin_shutdown();
    assert_eq!(controller.create(first), Err(AdmissionError::Closing));
    assert_eq!(
        controller.create(intent("later")),
        Err(AdmissionError::Closing)
    );
    assert_eq!(
        controller.repeat(&first_id),
        Err(RepeatError::Admission(AdmissionError::Closing))
    );
    assert!(receiver.try_recv().is_err());
}

#[test]
fn closed_host_missing_source_and_share_limit_return_typed_admission_errors() {
    let (closed_controller, receiver) = controller();
    let existing = closed_controller.create(intent("first")).unwrap();
    receiver.try_recv().unwrap();
    assert_eq!(
        closed_controller.repeat("missing-operation"),
        Err(RepeatError::SourceNotFound)
    );

    closed_controller.shared.update(|draft| {
        draft.set_connection(Connection::Closed(Err(
            crate::HostFailure::ReleaseUnconfirmed("host exited".into()),
        )));
    });
    assert_eq!(
        closed_controller.create(intent("after-host-closed")),
        Err(AdmissionError::HostClosed)
    );
    assert_eq!(
        closed_controller.repeat(&existing),
        Err(RepeatError::Admission(AdmissionError::HostClosed))
    );

    let (full_controller, full_receiver) = controller();
    for index in 0..MAXIMUM_OPERATIONS {
        full_controller
            .create(intent(&format!("op-{index}")))
            .unwrap();
        let _ = full_receiver.try_recv();
    }
    assert_eq!(
        full_controller.create(intent("overflow")),
        Err(AdmissionError::ShareLimitReached)
    );
    let retained_id = full_controller.model().operations[0].id.clone();
    assert_eq!(
        full_controller.repeat(&retained_id),
        Err(RepeatError::Admission(AdmissionError::ShareLimitReached))
    );
}

#[test]
fn retry_after_a_full_local_queue_creates_from_the_retained_selection() {
    let (controller, receiver) = controller();
    for index in 0..COMMAND_QUEUE_CAPACITY {
        controller
            .create(intent(&format!("queued-{index}")))
            .unwrap();
    }
    let selection = intent("retry-me");
    let roots = selection.roots.clone();
    let failed = controller.create(selection).unwrap();
    assert!(
        controller
            .model()
            .operations
            .last()
            .unwrap()
            .error()
            .is_some()
    );
    while receiver.try_recv().is_ok() {}
    let repeated = controller.repeat(&failed).unwrap();
    assert_ne!(failed, repeated);
    let Command::Create {
        operation_id,
        paths,
    } = receiver.try_recv().unwrap()
    else {
        panic!("A local rejection has no host operation to repeat");
    };
    assert_eq!(operation_id, repeated);
    assert_eq!(
        paths,
        roots
            .iter()
            .map(|path| path.to_str().unwrap())
            .collect::<Vec<_>>()
    );
}

#[test]
fn model_notifications_coalesce_and_unchanged_state_does_not_wake() {
    let (controller, _receiver) = controller();
    let initial = controller.model();
    controller
        .shared
        .update(|draft| draft.set_connection(Connection::Connected));
    controller
        .shared
        .update(|draft| draft.set_connection(Connection::Reconnecting("lost".into())));
    assert_eq!(controller.updates.len(), 1);
    controller.updates.try_recv().unwrap();
    let latest = controller.model();
    assert!(!Arc::ptr_eq(&initial, &latest));
    controller
        .shared
        .update(|draft| draft.set_connection(Connection::Reconnecting("lost".into())));
    assert!(controller.updates.try_recv().is_err());
    assert!(Arc::ptr_eq(&latest, &controller.model()));
    controller.refresh_preferences();
    assert!(controller.updates.try_recv().is_err());
    assert!(Arc::ptr_eq(&latest, &controller.model()));
}

#[test]
fn submission_publishes_a_distinct_snapshot_when_previous_is_retained() {
    let (controller, _receiver) = controller();
    let before = controller.model();
    controller.create(intent("file.txt")).unwrap();
    let after = controller.model();
    assert!(!Arc::ptr_eq(&before, &after));
    assert_eq!(before.operations.len(), 0);
    assert_eq!(after.operations.len(), 1);
}

#[test]
fn account_and_setup_submissions_record_pending_and_local_failure_atomically() {
    let (controller, _receiver) = controller();
    let account_id = controller.account(AccountCommand::Refresh).unwrap();
    assert_eq!(
        controller.model().account_request,
        AccountRequest::Pending {
            id: account_id,
            action: AccountAction::Refresh,
        }
    );
    assert!(controller.model().account_busy());
    assert!(controller.model().has_unfinished_work());

    let setup_id = controller.edit_preference("share:1", PreferenceEdit::Mode(RelayMode::Selected));
    assert_eq!(
        controller.model().setup_request,
        SetupRequest::Pending {
            id: setup_id,
            operation_id: "share:1".into(),
            kind: SetupRequestKind::Configure,
        }
    );
    assert!(controller.model().setup_pending());

    controller.begin_shutdown();
    assert!(controller.account(AccountCommand::Refresh).is_none());
    assert!(matches!(
        controller.model().account_request,
        AccountRequest::Rejected {
            error: AccountSubmissionError::Closing,
            ..
        }
    ));
    assert!(controller.model().action_events.latest().is_none());
    let rejected_id = controller.edit_preference("", PreferenceEdit::Mode(RelayMode::Automatic));
    assert!(matches!(
        &controller.model().setup_request,
        SetupRequest::Rejected { id, .. } if id == &rejected_id
    ));
    assert!(matches!(
        controller.model().setup_settlement(&rejected_id),
        Some(SetupSettlement::Failed(_))
    ));
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn local_account_rejections_preserve_the_action_without_queuing_or_starting_work() {
    let (controller, receiver) = controller();
    let oversized = AccountCommand::Login {
        username: "user".into(),
        password: "x".repeat(300 * 1024),
    };
    assert!(controller.account(oversized).is_none());
    assert!(matches!(
        controller.model().account_request,
        AccountRequest::Rejected {
            action: AccountAction::Login,
            error: AccountSubmissionError::RequestTooLarge,
            ..
        }
    ));
    assert!(receiver.try_recv().is_err());

    for _ in 0..COMMAND_QUEUE_CAPACITY {
        controller.commands.try_send(Command::Preferences).unwrap();
    }
    assert!(controller.account(AccountCommand::Resume).is_none());
    assert!(matches!(
        controller.model().account_request,
        AccountRequest::Rejected {
            action: AccountAction::Resume,
            error: AccountSubmissionError::QueueFull,
            ..
        }
    ));
    drop(receiver);
    assert!(controller.account(AccountCommand::Refresh).is_none());
    assert!(matches!(
        controller.model().account_request,
        AccountRequest::Rejected {
            error: AccountSubmissionError::ChannelClosed,
            ..
        }
    ));
    assert!(!controller.model().account_busy());
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn cancel_setup_ignores_terminal_and_superseded_setups() {
    let (controller, receiver) = controller();
    let first = controller.edit_preference("", PreferenceEdit::Mode(RelayMode::Selected));
    let _ = receiver.try_recv().unwrap();

    // Terminal setup (Finished): late cancel must not re-enter Pending or queue a command.
    let finished: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [],
        "setup": { "state": "finished", "id": first }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(finished));
    assert_eq!(controller.model().setup_request, SetupRequest::Idle);
    assert_eq!(
        controller.model().setup_settlement(&first),
        Some(SetupSettlement::Finished)
    );
    assert!(!controller.cancel_setup(&first));
    assert!(receiver.try_recv().is_err());
    assert_eq!(controller.model().setup_request, SetupRequest::Idle);
    assert!(!controller.model().setup_pending());
    assert!(!controller.model().has_unfinished_work());

    // Starting a new setup: cancelling the old setup must not clobber the active one.
    let second = controller.edit_preference("share:2", PreferenceEdit::Mode(RelayMode::Automatic));
    let _ = receiver.try_recv().unwrap();
    assert!(!controller.cancel_setup(&first));
    assert!(receiver.try_recv().is_err());
    assert_eq!(
        controller.model().setup_request,
        SetupRequest::Pending {
            id: second.clone(),
            operation_id: "share:2".into(),
            kind: SetupRequestKind::Configure,
        }
    );

    // Active setup can be cancelled once; duplicate cancel while pending is ignored.
    assert!(controller.cancel_setup(&second));
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::CancelSetup { setup_id } if setup_id == second
    ));
    assert_eq!(
        controller.model().setup_request,
        SetupRequest::Pending {
            id: second.clone(),
            operation_id: "share:2".into(),
            kind: SetupRequestKind::Cancel {
                acknowledged: false,
            },
        }
    );
    assert!(!controller.cancel_setup(&second));
    assert!(receiver.try_recv().is_err());

    // Terminal setup (Cancelled): late cancel is also ignored.
    let cancelled: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 2,
        "shares": [],
        "setup": { "state": "cancelled", "id": second }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(cancelled));
    assert!(!controller.cancel_setup(&second));
    assert!(receiver.try_recv().is_err());
    assert_eq!(controller.model().setup_request, SetupRequest::Idle);
    assert_eq!(
        controller.model().setup_settlement(&second),
        Some(SetupSettlement::Cancelled)
    );
    assert!(!controller.model().has_unfinished_work());
}

#[test]
fn cancel_setup_rejects_superseded_failed_setup_while_retry_is_pending() {
    let (controller, receiver) = controller();
    let first = controller.setup_relay(
        "share:1",
        RelayOperation::AddProfile,
        "https://relay.example".into(),
        RelayAccess::Pair,
    );
    let _ = receiver.try_recv().unwrap();

    // First setup fails with Recovery::Continue: still unfinished and cancellable.
    let failed: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [],
        "setup": {
            "state": "failed",
            "id": first,
            "operation_id": "share:1",
            "relay_url": "https://relay.example",
            "relay_operation": "add",
            "recovery": "continue",
            "error": { "code": "setup_failed", "message": "temporary network error" }
        }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(failed));
    assert_eq!(controller.model().setup_request, SetupRequest::Idle);
    assert!(controller.model().can_cancel_setup(&first));
    assert!(controller.model().can_cancel_current_setup());

    // User retries (`Configure("setup:2")`): before the host replies, cancelling the
    // superseded `first` setup must be rejected without clobbering `second`.
    let second = controller.setup_relay(
        "share:1",
        RelayOperation::AddProfile,
        "https://relay.example".into(),
        RelayAccess::Pair,
    );
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::Configure { setup, .. } if setup.id == second
    ));
    assert!(!controller.model().can_cancel_setup(&first));
    assert!(!controller.model().can_cancel_current_setup());
    assert!(controller.model().can_cancel_setup(&second));
    assert!(!controller.cancel_setup(&first));
    assert!(receiver.try_recv().is_err());
    assert_eq!(
        controller.model().setup_request,
        SetupRequest::Pending {
            id: second,
            operation_id: "share:1".into(),
            kind: SetupRequestKind::Configure,
        }
    );
}

#[test]
fn running_setup_clears_pending_configure_and_remains_cancellable() {
    let (controller, receiver) = controller();
    let active = controller.setup_relay(
        "share:1",
        RelayOperation::AddProfile,
        "https://relay.example".into(),
        RelayAccess::Pair,
    );
    let _ = receiver.try_recv().unwrap();

    // Once the host acknowledges `active` as Running, local Pending(Configure) clears
    // and the active running setup remains cancellable.
    let running: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [],
        "setup": {
            "state": "running",
            "id": active,
            "operation_id": "share:1",
            "relay_url": "https://relay.example",
            "relay_operation": "add"
        }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(running));
    assert_eq!(controller.model().setup_request, SetupRequest::Idle);
    assert!(!controller.model().setup_pending());
    assert!(controller.model().has_unfinished_work());
    assert_eq!(
        controller.model().in_flight_setup_id("share:1"),
        Some(active.as_str())
    );
    assert!(controller.model().can_cancel_setup(&active));
    assert!(controller.model().can_cancel_current_setup());

    // Cancelling the active running setup succeeds and immediately blocks duplicates.
    assert!(controller.cancel_setup(&active));
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::CancelSetup { setup_id } if setup_id == active
    ));
    assert!(!controller.model().can_cancel_current_setup());
    assert!(!controller.cancel_setup(&active));
    assert!(receiver.try_recv().is_err());
}

#[test]
fn guest_setup_marks_pending_blocks_duplicates_and_keeps_cancel_available() {
    let (controller, receiver) = controller();
    assert!(!controller.model().can_guest_current_setup());
    assert!(!controller.guest_setup("setup:1"));
    assert!(receiver.try_recv().is_err());

    let private_approval: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [],
        "setup": {
            "state": "running",
            "id": "setup:1",
            "operation_id": "share:1",
            "relay_url": "https://relay.example",
            "step": {
                "kind": "awaiting_approval",
                "approval": {
                    "source": "new", "user_code": "PAIR",
                    "verification_url": "https://console.example/approve",
                    "guest_available": false
                }
            }
        }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(private_approval));
    assert!(!controller.model().can_guest_current_setup());
    assert!(!controller.guest_setup("setup:1"));

    let open_approval: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 2,
        "shares": [],
        "setup": {
            "state": "running",
            "id": "setup:1",
            "operation_id": "share:1",
            "relay_url": "https://relay.example",
            "step": {
                "kind": "awaiting_approval",
                "approval": {
                    "source": "new", "user_code": "PAIR",
                    "verification_url": "https://console.example/approve",
                    "guest_available": true
                }
            }
        }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(open_approval));
    assert!(controller.model().can_guest_current_setup());

    // First click queues GuestSetup, marks Pending(Guest), and disables duplicates while keeping Cancel enabled.
    assert!(controller.guest_setup("setup:1"));
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::GuestSetup { setup_id } if setup_id == "setup:1"
    ));
    assert_eq!(
        controller.model().setup_request,
        SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: "share:1".into(),
            kind: SetupRequestKind::Guest,
        }
    );
    assert!(!controller.model().can_guest_current_setup());
    assert!(!controller.guest_setup("setup:1"));
    assert!(receiver.try_recv().is_err());
    assert!(controller.model().can_cancel_current_setup());

    // Cancelling while Guest is pending still succeeds and keeps Guest disabled.
    assert!(controller.cancel_setup("setup:1"));
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::CancelSetup { setup_id } if setup_id == "setup:1"
    ));
    assert!(!controller.model().can_guest_current_setup());
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn guest_setup_local_rejection_routes_to_setup_request_without_global_feedback() {
    let (controller, _receiver) = controller();
    let open_approval: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [],
        "setup": {
            "state": "running",
            "id": "setup:1",
            "relay_url": "https://relay.example",
            "step": {
                "kind": "awaiting_approval",
                "approval": {
                    "source": "new", "user_code": "PAIR",
                    "verification_url": "https://console.example/approve",
                    "guest_available": true
                }
            }
        }
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(open_approval));
    controller.begin_shutdown();

    assert!(controller.guest_setup("setup:1"));
    assert!(matches!(
        &controller.model().setup_request,
        SetupRequest::Rejected { id, .. } if id == "setup:1"
    ));
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn redemption_reconciles_its_own_receipt_without_blocking_quit() {
    let (controller, receiver) = controller();
    let submit = || controller.redeem_supershare_code("private".into(), "opaque".into());
    let id = submit().unwrap();
    assert!(submit().is_none());
    assert!(!controller.model().has_unfinished_work());
    let command = receiver.try_recv().unwrap();
    let wire = serde_json::to_value(&command).unwrap();
    assert_eq!(wire["command"], "redeem_supershare_code");
    assert_eq!(wire["supershare"]["idempotency_key"], "opaque");
    let snapshot = |revision: u64, operation_id: &str| {
        serde_json::from_value(serde_json::json!({
            "revision": revision, "session_id":"session","shares":[],
            "supershare_redemption":{"operation_id":operation_id,"state":"succeeded","plan":"month"}
        }))
        .unwrap()
    };
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Reconnecting("closed".into()));
        draft.write().reconcile(snapshot(1, "previous"));
        assert!(draft.read().supershare_request.result(&id).is_none());
        draft.set_connection(Connection::Connected);
        draft.write().reconcile(snapshot(2, &id));
        draft.write().supershare_request.fail(&id);
    });
    assert_eq!(
        controller.model().supershare_request.result(&id),
        Some(RedemptionStatus::Succeeded {
            plan: SuperSharePlan::Month
        })
    );
    let next = submit().unwrap();
    controller.shared.update(|draft| {
        draft.write().reconcile(snapshot(3, &id));
        draft.write().supershare_request.fail(&next);
    });
    assert_eq!(
        controller.model().supershare_request.result(&next),
        Some(RedemptionStatus::Unavailable)
    );
    let last = submit().unwrap();
    controller
        .shared
        .update(|draft| draft.set_connection(Connection::Closed(Ok(()))));
    assert_eq!(
        controller.model().supershare_request.result(&last),
        Some(RedemptionStatus::Unavailable)
    );
    assert!(submit().is_none());
}

#[test]
fn queued_stop_and_cancel_clear_unfinished_work_immediately_and_reconcile_cleanly() {
    let (controller, receiver) = controller();
    let live: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [{
            "operation_id": "op:live",
            "state": "sharing",
            "task_id": "engine:1",
            "url": "https://example.test/s/1#key"
        }]
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(live));
    assert!(controller.model().has_unfinished_work());

    assert_eq!(
        controller.stop_operation("op:live"),
        StopOutcome::Queued(StopKind::Stop)
    );
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::Stop {
            operation_id,
            task_id,
        } if operation_id == "op:live" && task_id == "engine:1"
    ));
    assert!(controller.model().is_operation_stopping("op:live"));
    assert!(!controller.model().has_unfinished_work());

    // A duplicate stop while already locally stopping is ignored without re-enqueuing.
    assert_eq!(
        controller.stop_operation("op:live"),
        StopOutcome::AlreadyEnded
    );
    assert!(receiver.try_recv().is_err());

    // A stale snapshot predating the stop command must not drop the local stop fence.
    let stale: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 2,
        "shares": [{
            "operation_id": "op:live",
            "state": "sharing",
            "task_id": "engine:1",
            "url": "https://example.test/s/1#key"
        }]
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(stale));
    assert!(controller.model().is_operation_stopping("op:live"));
    assert!(!controller.model().has_unfinished_work());

    // Once the host reports Stopping, the local fence is pruned while host state owns it.
    let host_stopping: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 3,
        "shares": [{
            "operation_id": "op:live",
            "state": "stopping",
            "task_id": "engine:1"
        }]
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(host_stopping));
    assert!(controller.model().stopping_operations.is_empty());
    assert!(controller.model().is_operation_stopping("op:live"));
    assert!(!controller.model().has_unfinished_work());
}

#[test]
fn stop_operation_routes_pre_live_states_to_cancel_and_skips_ended_operations() {
    let (controller, receiver) = controller();
    let submitting = controller.create(intent("submitting.txt")).unwrap();
    let _ = receiver.try_recv().unwrap();
    assert_eq!(
        controller.stop_operation(&submitting),
        StopOutcome::Queued(StopKind::Cancel)
    );
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::Cancel { operation_id } if operation_id == submitting
    ));
    assert!(controller.model().is_operation_stopping(&submitting));

    let snapshot: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [
            {
                "operation_id": "op:auth",
                "state": "awaiting_authorization",
                "authorization": { "kind": "official" }
            },
            {
                "operation_id": "op:config",
                "state": "awaiting_configuration",
                "blocking": { "reason": "configuration_required", "recovery": "configure" }
            },
            {
                "operation_id": "op:network",
                "state": "awaiting_network",
                "blocking": { "reason": "directory_unavailable", "recovery": "retry" }
            },
            { "operation_id": "op:admit", "state": "admitting" },
            { "operation_id": "op:prep", "state": "preparing", "task_id": "engine:prep" },
            { "operation_id": "op:stopping", "state": "stopping", "task_id": "engine:stop" },
            {
                "operation_id": "op:finished",
                "state": "finished",
                "result": { "outcome": "failed", "stop_reason": "none" }
            }
        ]
    }))
    .unwrap();
    controller.shared.update(|draft| {
        let model = draft.write();
        model.reconcile(snapshot);
        model.operations.push(Operation {
            id: "op:rejected".into(),
            paths: Vec::new(),
            state: OperationState::Rejected(Failure::new("submission_failed", "invalid")),
        });
    });

    for op_id in ["op:auth", "op:config", "op:network", "op:admit", "op:prep"] {
        assert_eq!(
            controller.stop_operation(op_id),
            StopOutcome::Queued(StopKind::Cancel),
            "{op_id}"
        );
        assert!(matches!(
            receiver.try_recv().unwrap(),
            Command::Cancel { operation_id } if operation_id == op_id
        ));
        assert!(controller.model().is_operation_stopping(op_id), "{op_id}");
    }

    for op_id in ["op:stopping", "op:finished", "op:rejected", "op:missing"] {
        assert_eq!(
            controller.stop_operation(op_id),
            StopOutcome::AlreadyEnded,
            "{op_id}"
        );
        assert!(receiver.try_recv().is_err(), "{op_id}");
    }
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn stop_operation_reports_enqueue_failure_without_installing_stop_fence() {
    let (controller, receiver) = controller();
    let live: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "session",
        "revision": 1,
        "shares": [{
            "operation_id": "op:live",
            "state": "sharing",
            "task_id": "engine:1",
            "url": "https://example.test/s/1#key"
        }]
    }))
    .unwrap();
    controller
        .shared
        .update(|draft| draft.write().reconcile(live));

    // Saturate the bounded command queue to force QueueFull on stop_operation.
    for _ in 0..COMMAND_QUEUE_CAPACITY {
        controller.refresh_preferences();
    }
    assert_eq!(controller.stop_operation("op:live"), StopOutcome::Failed);
    let after_first = controller.model();
    assert!(after_first.action_events.latest().unwrap().result.is_err());
    assert!(!after_first.is_operation_stopping("op:live"));
    assert!(after_first.has_unfinished_work());

    // A second attempt deserves its own feedback even for the same queue error.
    assert_eq!(controller.stop_operation("op:live"), StopOutcome::Failed);
    let after_second = controller.model();
    assert_eq!(
        after_second
            .action_events
            .since(&after_first.action_events)
            .count(),
        1
    );
    assert_eq!(
        after_second.action_events.latest().unwrap().result,
        after_first.action_events.latest().unwrap().result
    );
    assert!(!after_second.is_operation_stopping("op:live"));
    assert!(after_second.has_unfinished_work());

    // Admission alone cannot confirm that the host stopped the share.
    while receiver.try_recv().is_ok() {}
    assert_eq!(
        controller.stop_operation("op:live"),
        StopOutcome::Queued(StopKind::Stop)
    );
    assert_eq!(controller.model().action_events, after_second.action_events);
    assert!(controller.model().is_operation_stopping("op:live"));
}

#[test]
fn stop_operation_fails_cleanly_when_closing_or_disconnected() {
    let (closing_controller, _receiver) = controller();
    let live = || -> Snapshot {
        serde_json::from_value(serde_json::json!({
            "session_id": "session",
            "revision": 1,
            "shares": [{
                "operation_id": "op:live",
                "state": "sharing",
                "task_id": "engine:1",
                "url": "https://example.test/s/1#key"
            }]
        }))
        .unwrap()
    };
    closing_controller
        .shared
        .update(|draft| draft.write().reconcile(live()));
    closing_controller.begin_shutdown();
    assert_eq!(
        closing_controller.stop_operation("op:live"),
        StopOutcome::Failed
    );
    assert!(!closing_controller.model().is_operation_stopping("op:live"));

    let (disconnected_controller, receiver) = controller();
    disconnected_controller
        .shared
        .update(|draft| draft.write().reconcile(live()));
    drop(receiver);
    assert_eq!(
        disconnected_controller.stop_operation("op:live"),
        StopOutcome::Failed
    );
    assert!(
        !disconnected_controller
            .model()
            .is_operation_stopping("op:live")
    );
}

#[test]
fn coalesced_failures_remain_distinct_without_replaying_on_later_updates() {
    let (controller, receiver) = controller();
    drop(receiver);
    let initial = controller.model();
    assert!(!controller.receive_clear_completed());
    assert!(!controller.receive_pause("other"));
    let latest = controller.model();
    let events = latest
        .action_events
        .since(&initial.action_events)
        .collect::<Vec<_>>();
    assert_eq!(events.len(), 2);
    assert_eq!(events[0].action, HostAction::ClearCompleted);
    assert_eq!(events[1].action, HostAction::Pause("other".into()));
    assert!(events[1].sequence > events[0].sequence);
    assert!(events.iter().all(|event| event.result.is_err()));
    controller.refresh_preferences();
    let refreshed = controller.model();
    assert!(
        refreshed
            .refresh_failures
            .contains_key(&RefreshSource::Preferences)
    );
    assert_eq!(
        refreshed.action_events.since(&latest.action_events).count(),
        0
    );
}
