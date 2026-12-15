use super::*;

#[test]
fn share_wire_contract_enforces_state_specific_payloads() {
    let source = serde_json::json!({
        "operation_id": "selection", "state": "awaiting_network",
        "blocking": { "reason": "directory_unavailable", "recovery": "retry", "retry_at_ms": 12345 }
    });
    let share: Share = serde_json::from_value(source).unwrap();
    assert_eq!(
        share.state,
        ShareState::AwaitingNetwork {
            blocking: CreationBlock {
                reason: BlockingReason::DirectoryUnavailable,
                recovery: RecoveryAction::Retry,
                retry_at_ms: Some(12345),
            },
            error: None,
        }
    );
    for invalid in [
        serde_json::json!({ "operation_id": "selection", "state": "awaiting_network" }),
        serde_json::json!({ "operation_id": "selection", "state": "awaiting_authorization" }),
        serde_json::json!({ "operation_id": "selection", "state": "sharing", "task_id": "engine:1" }),
        serde_json::json!({ "operation_id": "selection", "state": "finished" }),
    ] {
        assert!(
            serde_json::from_value::<Share>(invalid.clone()).is_err(),
            "accepted illegal wire share: {invalid}"
        );
    }
    let setup: Setup = serde_json::from_value(serde_json::json!({
        "state": "finished", "id": "setup:1"
    }))
    .unwrap();
    assert!(
        matches!(setup, Setup::Finished { context } if context.operation_id.is_empty() && !context.relay_removed)
    );
    let removed_setup: Setup = serde_json::from_value(serde_json::json!({
        "state": "finished", "id": "setup:2", "operation_id": "share:1", "relay_removed": true
    }))
    .unwrap();
    assert!(
        matches!(removed_setup, Setup::Finished { context } if context.operation_id == "share:1" && context.relay_removed)
    );

    let with_backup: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "share", "state": "sharing", "task_id": "engine:1",
        "url": "https://ws.example/id#key", "backup_url": "https://backup.example/id#key",
        "relay": { "available": 1, "total": 2, "ever_ready": true, "terminal": 0 }
    }))
    .unwrap();
    assert_eq!(
        with_backup.state,
        ShareState::Sharing {
            task_id: "engine:1".into(),
            url: "https://ws.example/id#key".into(),
            backup_url: Some("https://backup.example/id#key".into()),
            relay: Some(RelayAvailability {
                available: 1,
                total: 2,
                ever_ready: true,
                terminal: 0,
            }),
        }
    );

    let frontend_required: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "missing-front",
        "state": "awaiting_configuration",
        "blocking": { "reason": "frontend_required", "recovery": "configure" },
        "error": { "code": "frontend_required", "message": "configure a receiver website before sharing" }
    }))
    .unwrap();
    assert_eq!(
        frontend_required.state,
        ShareState::AwaitingConfiguration {
            blocking: CreationBlock {
                reason: BlockingReason::FrontendRequired,
                recovery: RecoveryAction::Configure,
                retry_at_ms: None,
            },
            error: Some(Failure::new(
                "frontend_required",
                "configure a receiver website before sharing",
            )),
        }
    );
}

fn snapshot(revision: u64, shares: Vec<Share>) -> Snapshot {
    Snapshot {
        session_id: "first".into(),
        revision,
        shares,
        setup: Setup::Idle,
        preferences: crate::RelayPreferences::default(),
        account: None,
        supershare_redemption: None,
        sender_trace: crate::SenderTrace::Off,
        receive_session: None,
        receives: Vec::new(),
    }
}

fn accepted(id: &str, state: ShareState) -> Share {
    Share {
        operation_id: id.into(),
        created_at_ms: 0,
        selection: None,
        omissions: None,
        state,
    }
}

fn sharing(id: &str) -> ShareState {
    ShareState::Sharing {
        task_id: format!("engine:{id}"),
        url: "https://example.test/share#key".into(),
        backup_url: None,
        relay: None,
    }
}

fn stopping(id: &str) -> ShareState {
    ShareState::Stopping {
        task_id: Some(format!("engine:{id}")),
    }
}

fn finished(outcome: Outcome, authorization: Option<ShareAuthorization>) -> ShareState {
    ShareState::Finished {
        result: Completion {
            outcome,
            stop_reason: StopReason::None,
            error: String::new(),
            cleanup_error: String::new(),
        },
        error: None,
        authorization,
    }
}

#[test]
fn snapshots_cannot_move_backwards_or_cross_host_sessions() {
    let mut model = Model::default();
    model.reconcile(snapshot(5, vec![accepted("one", stopping("one"))]));
    model.reconcile(snapshot(3, vec![accepted("one", sharing("one"))]));
    model.reconcile(Snapshot {
        session_id: "retired".into(),
        revision: 100,
        shares: vec![],
        setup: Setup::Idle,
        preferences: crate::RelayPreferences::default(),
        account: None,
        supershare_redemption: None,
        sender_trace: crate::SenderTrace::Off,
        receive_session: None,
        receives: Vec::new(),
    });
    assert_eq!(model.revision, 5);
    assert_eq!(model.operations[0].share().unwrap().state, stopping("one"));
    model.reconcile(snapshot(
        6,
        vec![accepted("one", finished(Outcome::Stopped, None))],
    ));
    assert_eq!(
        model.operations[0].share().unwrap().state,
        finished(Outcome::Stopped, None)
    );
}

#[test]
fn reconnect_keeps_selections_and_creates_not_yet_admitted() {
    let mut model = Model::default();
    for id in ["one", "two"] {
        model.operations.push(Operation {
            id: id.into(),
            paths: vec![format!("{id}.txt").into()],
            state: OperationState::Submitting,
        });
    }
    model.reconcile(snapshot(1, vec![]));
    model.reconcile(snapshot(2, vec![accepted("one", sharing("one"))]));
    assert_eq!(model.operations.len(), 2);
    assert_eq!(
        model.operations[0].paths,
        [std::path::PathBuf::from("one.txt")]
    );
    assert!(matches!(
        model.operations[1].state,
        OperationState::Submitting
    ));
    model.reconcile(snapshot(
        3,
        vec![
            accepted("one", sharing("one")),
            accepted("two", sharing("two")),
        ],
    ));
    assert_eq!(model.operations.len(), 2);
    assert!(
        model
            .operations
            .iter()
            .all(|operation| operation.share().is_some())
    );
}

#[test]
fn waits_for_official_authorization_covers_live_and_repeated_waits() {
    let official = accepted(
        "official",
        ShareState::AwaitingAuthorization {
            authorization: ShareAuthorization::Official,
        },
    );
    let self_hosted = accepted(
        "self-hosted",
        ShareState::AwaitingAuthorization {
            authorization: ShareAuthorization::SelfHosted {
                relay_url: "https://relay.example".into(),
            },
        },
    );
    let finished_official = accepted(
        "finished",
        finished(Outcome::Failed, Some(ShareAuthorization::Official)),
    );

    let mut model = Model::default();
    model.reconcile(snapshot(1, vec![official, self_hosted, finished_official]));

    assert!(model.waits_for_official_authorization("official"));
    assert!(!model.waits_for_official_authorization("self-hosted"));
    assert!(!model.waits_for_official_authorization("finished"));
}

#[test]
fn setup_cancel_request_settles_if_setup_finishes_first() {
    let mut model = Model {
        setup_request: crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Cancel {
                acknowledged: false,
            },
        },
        ..Model::default()
    };
    let finished_setup: Setup = serde_json::from_value(serde_json::json!({
        "state": "finished",
        "id": "setup:1",
        "relay_saved": true
    }))
    .unwrap();
    let mut next = snapshot(1, vec![]);
    next.setup = finished_setup;
    model.reconcile(next);
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert_eq!(
        model.setup_settlement("setup:1"),
        Some(crate::SetupSettlement::Finished)
    );
}

#[test]
fn setup_settlement_reconciles_host_state_without_local_request_mirror() {
    let mut model = Model::default();

    // Adopted busy setup with SetupRequest::Idle stays unsettled while busy,
    // then settles directly from authoritative host snapshots.
    let mut running = snapshot(1, vec![]);
    running.setup = serde_json::from_value(serde_json::json!({
        "state": "running",
        "id": "setup:1",
        "operation_id": "share:a",
        "relay_url": "https://relay.example"
    }))
    .unwrap();
    model.reconcile(running);
    assert_eq!(model.in_flight_setup_id("share:a"), Some("setup:1"));
    assert_eq!(model.setup_settlement("setup:1"), None);

    let mut finished = snapshot(2, vec![]);
    finished.setup = serde_json::from_value(serde_json::json!({
        "state": "finished",
        "id": "setup:1",
        "operation_id": "share:a",
        "relay_saved": true
    }))
    .unwrap();
    model.reconcile(finished);
    assert_eq!(
        model.setup_settlement("setup:1"),
        Some(crate::SetupSettlement::Finished)
    );
    assert_eq!(model.setup_settlement("setup:other"), None);
    assert_eq!(model.setup_settlement(""), None);

    // Unfinished Failed(Cancel) clears pending request without settling early;
    // when share cancellation drives the same setup to Cancelled, it settles cleanly.
    model.setup_request = crate::SetupRequest::Pending {
        id: "setup:2".into(),
        operation_id: "share:a".into(),
        kind: crate::SetupRequestKind::Configure,
    };
    let mut cancel_required = snapshot(3, vec![]);
    cancel_required.setup = serde_json::from_value(serde_json::json!({
        "state": "failed",
        "id": "setup:2",
        "operation_id": "share:a",
        "recovery": "cancel",
        "error": { "code": "setup_failed", "message": "settings changed" }
    }))
    .unwrap();
    model.reconcile(cancel_required);
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert_eq!(model.setup_settlement("setup:2"), None);

    let mut cancelling = snapshot(4, vec![]);
    cancelling.setup = serde_json::from_value(serde_json::json!({
        "state": "cancelling",
        "id": "setup:2",
        "operation_id": "share:a"
    }))
    .unwrap();
    model.reconcile(cancelling);
    assert_eq!(model.in_flight_setup_id("share:a"), Some("setup:2"));
    assert_eq!(model.setup_settlement("setup:2"), None);

    let mut cancelled = snapshot(5, vec![]);
    cancelled.setup = serde_json::from_value(serde_json::json!({
        "state": "cancelled",
        "id": "setup:2",
        "operation_id": "share:a"
    }))
    .unwrap();
    model.reconcile(cancelled);
    assert_eq!(
        model.setup_settlement("setup:2"),
        Some(crate::SetupSettlement::Cancelled)
    );

    // Terminal host failure (recovery: restart) settles as Failed from host state.
    let mut failed = snapshot(6, vec![]);
    failed.setup = serde_json::from_value(serde_json::json!({
        "state": "failed",
        "id": "setup:3",
        "recovery": "restart",
        "error": { "code": "setup_failed", "message": "relay unreachable" }
    }))
    .unwrap();
    model.reconcile(failed);
    assert_eq!(
        model.setup_settlement("setup:3"),
        Some(crate::SetupSettlement::Failed(&Failure::new(
            "setup_failed",
            "relay unreachable"
        )))
    );

    // A rejected CancelSetup while host is still Running must not settle early
    // or override a subsequent authoritative Finished snapshot.
    let mut still_running = snapshot(7, vec![]);
    still_running.setup = serde_json::from_value(serde_json::json!({
        "state": "running",
        "id": "setup:4",
        "relay_url": "https://relay.example"
    }))
    .unwrap();
    model.reconcile(still_running);
    model.setup_request = crate::SetupRequest::Rejected {
        id: "setup:4".into(),
        error: Failure::new("request_rejected", "cancel command rejected"),
    };
    assert_eq!(model.setup_settlement("setup:4"), None);

    let mut completed_after_cancel_reject = snapshot(8, vec![]);
    completed_after_cancel_reject.setup = serde_json::from_value(serde_json::json!({
        "state": "finished",
        "id": "setup:4",
        "relay_saved": true
    }))
    .unwrap();
    model.reconcile(completed_after_cancel_reject);
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert_eq!(
        model.setup_settlement("setup:4"),
        Some(crate::SetupSettlement::Finished)
    );

    // Local/host rejection for a command that never entered Model::setup settles as Failed.
    model.setup_request = crate::SetupRequest::Rejected {
        id: "setup:5".into(),
        error: Failure::new("request_rejected", "invalid relay URL"),
    };
    assert_eq!(
        model.setup_settlement("setup:5"),
        Some(crate::SetupSettlement::Failed(&Failure::new(
            "request_rejected",
            "invalid relay URL"
        )))
    );
}

#[test]
fn in_flight_setup_id_respects_operation_ownership() {
    let mut model = Model {
        setup_request: crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: "share:a".into(),
            kind: crate::SetupRequestKind::Configure,
        },
        ..Model::default()
    };
    assert_eq!(model.in_flight_setup_id("share:a"), Some("setup:1"));
    assert_eq!(model.in_flight_setup_id("share:b"), None);
    assert_eq!(model.in_flight_setup_id(""), Some("setup:1"));

    model.setup_request = crate::SetupRequest::Pending {
        id: "setup:2".into(),
        operation_id: String::new(),
        kind: crate::SetupRequestKind::Configure,
    };
    assert_eq!(model.in_flight_setup_id("share:b"), None);
    assert_eq!(model.in_flight_setup_id(""), Some("setup:2"));

    // After reconnect, a busy host setup without a local pending request still enforces ownership.
    model.setup_request = crate::SetupRequest::Idle;
    model.setup = serde_json::from_value(serde_json::json!({
        "state": "running",
        "id": "setup:3",
        "operation_id": "share:a",
        "relay_url": "https://relay.example"
    }))
    .unwrap();
    assert_eq!(model.in_flight_setup_id("share:a"), Some("setup:3"));
    assert_eq!(model.in_flight_setup_id("share:b"), None);
    assert_eq!(model.in_flight_setup_id(""), Some("setup:3"));

    model.setup = serde_json::from_value(serde_json::json!({
        "state": "finished",
        "id": "setup:3",
        "operation_id": "share:a",
        "relay_saved": true
    }))
    .unwrap();
    assert_eq!(model.in_flight_setup_id("share:a"), None);
    assert_eq!(model.in_flight_setup_id(""), None);
}

#[test]
fn structured_share_failure_and_omissions_wire_contract_deserializes() {
    let failed: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "cloud-op",
        "state": "finished",
        "result": { "outcome": "failed", "stop_reason": "none", "error": "fallback" },
        "error": {
            "code": "startup_failed",
            "message": "fallback",
            "engine_code": "source_cloud_placeholder",
            "source_path": "C:\\Users\\alice\\OneDrive\\deck.pptx"
        }
    }))
    .unwrap();
    let failure = failed.failure().unwrap();
    assert_eq!(failure.code, "startup_failed");
    assert_eq!(
        failure.engine_code.as_deref(),
        Some("source_cloud_placeholder")
    );
    assert_eq!(
        failure.source_path.as_deref(),
        Some("C:\\Users\\alice\\OneDrive\\deck.pptx")
    );

    let invalid_name: Failure = serde_json::from_value(serde_json::json!({
        "code": "startup_failed",
        "message": "fallback",
        "engine_code": "source_invalid_name",
        "source_path": "C:\\work\\invoice\u{200B}.pdf",
        "source_invalid_name": { "reason": "control_or_format", "code_point": "U+200B" }
    }))
    .unwrap();
    assert_eq!(
        invalid_name.source_invalid_name.as_deref(),
        Some(&SourceInvalidName::ControlOrFormat {
            code_point: Some("U+200B".into())
        })
    );
    let future_reason: SourceInvalidName =
        serde_json::from_value(serde_json::json!({ "reason": "future_policy_rule" })).unwrap();
    assert_eq!(future_reason, SourceInvalidName::Unknown);

    let sharing_with_omissions: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "mixed-op",
        "state": "sharing",
        "task_id": "engine:1",
        "url": "https://ws.example/id#key",
        "omissions": {
            "count": 2,
            "samples": [
                { "name": "remote.docx", "reason": "cloud_placeholder" }
            ]
        }
    }))
    .unwrap();
    let omissions = sharing_with_omissions.omissions.unwrap();
    assert_eq!(omissions.count, 2);
    assert_eq!(omissions.samples.len(), 1);
    assert_eq!(omissions.samples[0].name, "remote.docx");
    assert_eq!(omissions.samples[0].reason, "cloud_placeholder");

    let blocked_config: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "config-op",
        "state": "awaiting_configuration",
        "blocking": { "reason": "settings_unavailable", "recovery": "repair_settings" },
        "error": {
            "code": "settings_unavailable",
            "message": "fallback",
            "config_failure": {
                "operation": "save",
                "kind": "invalid_relay",
                "origin": "environment",
                "path": "C:\\Users\\alice\\config.json",
                "field": "profiles[0].url",
                "reason": "relay_numeric_host",
                "reason_arg": "relay.123"
            }
        }
    }))
    .unwrap();
    let config_failure = blocked_config
        .failure()
        .and_then(|failure| failure.config_failure.as_deref())
        .unwrap();
    assert_eq!(config_failure.operation, crate::ConfigAccessOp::Save);
    assert_eq!(config_failure.kind, crate::ConfigFailureKind::InvalidRelay);
    assert_eq!(config_failure.origin, crate::ConfigPathOrigin::Environment);
    assert_eq!(
        config_failure.path.as_deref(),
        Some("C:\\Users\\alice\\config.json")
    );
    assert_eq!(config_failure.field.as_deref(), Some("profiles[0].url"));
    assert_eq!(
        config_failure.reason,
        Some(crate::ConfigFailureReason::RelayNumericHost)
    );
    assert_eq!(config_failure.reason_arg.as_deref(), Some("relay.123"));

    let account_view: crate::AccountView = serde_json::from_value(serde_json::json!({
        "status": {
            "active": true,
            "selection": "unknown", "state": "storage_error",
            "allowance": "stale",
            "remaining_bytes": 0,
            "remaining_priority_seconds": 0,
            "reason": "empty env"
        },
        "config_failure": {
            "operation": "load",
            "kind": "empty_env_path",
            "origin": "environment"
        }
    }))
    .unwrap();
    assert_eq!(
        account_view
            .config_failure
            .as_deref()
            .map(|failure| failure.kind),
        Some(crate::ConfigFailureKind::EmptyEnvPath)
    );

    for (raw, expected) in [
        ("symlink_loop", crate::ConfigFailureReason::SymlinkLoop),
        (
            "storage_unavailable",
            crate::ConfigFailureReason::StorageUnavailable,
        ),
        (
            "relay_reserved_query",
            crate::ConfigFailureReason::RelayReservedQuery,
        ),
        (
            "duplicate_relay_identity",
            crate::ConfigFailureReason::DuplicateRelayIdentity,
        ),
        (
            "too_many_active_relays",
            crate::ConfigFailureReason::TooManyActiveRelays,
        ),
    ] {
        let parsed: crate::ConfigFailure = serde_json::from_value(serde_json::json!({
            "operation": "load",
            "kind": "storage_io",
            "origin": "default",
            "reason": raw
        }))
        .unwrap();
        assert_eq!(parsed.reason, Some(expected));
    }
}

#[test]
fn registration_email_can_complete_as_a_resume() {
    let mut model = Model {
        account_request: crate::AccountRequest::Pending {
            id: "account:1".into(),
            action: crate::AccountAction::Email,
        },
        ..Model::default()
    };
    assert_eq!(model.in_flight_registration_id(), Some("account:1"));
    let mut recovered = snapshot(1, vec![]);
    recovered.account = Some(
        serde_json::from_value(serde_json::json!({
            "status": {
                "selection": "selected", "credential":"original-device",
                "active": true, "state": "ready", "account": "original",
                "allowance": "available", "remaining_bytes": 100, "remaining_priority_seconds": 10
            },
            "operation": {"id": "account:1", "state": "succeeded", "completed": "resume"}
        }))
        .unwrap(),
    );
    model.reconcile(recovered);
    assert_eq!(
        model.account_request,
        crate::AccountRequest::Succeeded {
            id: "account:1".into(),
            completed: crate::AccountAction::Resume,
        }
    );
}

#[test]
fn in_flight_registration_id_tracks_only_pending_registration_commands() {
    let mut model = Model {
        account_request: crate::AccountRequest::Pending {
            id: "account:1".into(),
            action: crate::AccountAction::Register,
        },
        ..Model::default()
    };
    assert_eq!(model.in_flight_registration_id(), Some("account:1"));

    for action in [
        crate::AccountAction::Login,
        crate::AccountAction::Password,
        crate::AccountAction::Nickname,
        crate::AccountAction::Refresh,
    ] {
        model.account_request = crate::AccountRequest::Pending {
            id: "account:2".into(),
            action,
        };
        assert_eq!(model.in_flight_registration_id(), None, "{action:?}");
    }

    model.account_request = crate::AccountRequest::Pending {
        id: "account:3".into(),
        action: crate::AccountAction::Register,
    };
    let mut failed_snapshot = snapshot(1, vec![]);
    failed_snapshot.account = Some(
        serde_json::from_value(serde_json::json!({
            "status": {
                "active": true,
                "selection": "signed_out", "state": "registration_required",
                "allowance": "stale",
                "remaining_bytes": 0,
                "remaining_priority_seconds": 0
            },
            "operation": {
                "id": "account:3",
                "state": "failed",
                "error": { "code": "rate_limited" }
            }
        }))
        .unwrap(),
    );
    model.reconcile(failed_snapshot);
    assert_eq!(model.in_flight_registration_id(), None);
    assert_eq!(
        model.account_request,
        crate::AccountRequest::Failed {
            id: "account:3".into(),
            error: crate::AccountFailure::new(crate::AccountFailureCode::RateLimited {
                retry_after_seconds: None
            }),
        }
    );
}

#[test]
fn can_cancel_setup_enforces_state_and_pending_request_ownership() {
    let mut model = Model::default();
    assert!(!model.can_cancel_setup(""));
    assert!(!model.can_cancel_current_setup());

    // Active Running setup is cancellable both before and after local Pending(Configure) clears.
    let mut running = snapshot(1, vec![]);
    running.setup = serde_json::from_value(serde_json::json!({
        "state": "running",
        "id": "setup:1",
        "operation_id": "share:a",
        "relay_url": "https://relay.example"
    }))
    .unwrap();
    model.setup_request = crate::SetupRequest::Pending {
        id: "setup:1".into(),
        operation_id: "share:a".into(),
        kind: crate::SetupRequestKind::Configure,
    };
    assert!(model.can_cancel_setup("setup:1"));
    model.reconcile(running);
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert!(model.can_cancel_setup("setup:1"));
    assert!(model.can_cancel_current_setup());
    assert!(!model.can_cancel_setup("setup:other"));

    // An adopted Cancelling setup (e.g. after reconnect with Idle request) is not re-cancellable.
    let mut cancelling = snapshot(2, vec![]);
    cancelling.setup = serde_json::from_value(serde_json::json!({
        "state": "cancelling",
        "id": "setup:1",
        "operation_id": "share:a"
    }))
    .unwrap();
    model.reconcile(cancelling);
    assert!(!model.can_cancel_setup("setup:1"));
    assert!(!model.can_cancel_current_setup());

    // Terminal failures (Restart / Blocked) have no pending enrollment to cancel.
    for (rev, recovery) in [(3, "restart"), (4, "blocked")] {
        let mut terminal_fail = snapshot(rev, vec![]);
        terminal_fail.setup = serde_json::from_value(serde_json::json!({
            "state": "failed",
            "id": format!("setup:{rev}"),
            "recovery": recovery,
            "error": { "code": "setup_failed", "message": "failed" }
        }))
        .unwrap();
        model.reconcile(terminal_fail);
        assert!(
            !model.can_cancel_setup(&format!("setup:{rev}")),
            "{recovery}"
        );
        assert!(!model.can_cancel_current_setup(), "{recovery}");
    }

    // CancelFailed is cancellable when idle, but disabled once a cancel or newer configure is pending.
    let mut cancel_failed = snapshot(5, vec![]);
    cancel_failed.setup = serde_json::from_value(serde_json::json!({
        "state": "cancel_failed",
        "id": "setup:5",
        "error": { "code": "setup_cancel_failed", "message": "offline" }
    }))
    .unwrap();
    model.reconcile(cancel_failed);
    assert!(model.can_cancel_setup("setup:5"));
    assert!(model.can_cancel_current_setup());

    model.setup_request = crate::SetupRequest::Pending {
        id: "setup:5".into(),
        operation_id: String::new(),
        kind: crate::SetupRequestKind::Cancel {
            acknowledged: false,
        },
    };
    assert!(!model.can_cancel_setup("setup:5"));
    assert!(!model.can_cancel_current_setup());
}

#[test]
fn reconcile_receive_snapshot_and_unfinished_work() {
    let payload: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "sess-1",
        "revision": 1,
        "shares": [],
        "receive_session": {
            "session_id": "rs:1",
            "state": "connected",
            "share_id": "share123",
            "connectivity": "auto",
            "synthetic_root": "0102030405060708090a0b0c0d0e0f10",
            "breadcrumbs": [{ "directory_id": "0102030405060708090a0b0c0d0e0f10", "name": "" }],
            "page_index": 0,
            "page_count": 1,
            "root_loaded": true,
            "entries": [{
                "kind": "file",
                "node_id": "1112131415161718191a1b1c1d1e1f20",
                "name": "clip.mp4",
                "canonical_path": "clip.mp4",
                "size": 1024
            }],
            "single_file": {
                "kind": "file",
                "node_id": "1112131415161718191a1b1c1d1e1f20",
                "name": "clip.mp4",
                "canonical_path": "clip.mp4",
                "size": 1024
            }
        },
        "receives": [{
            "operation_id": "receive:1",
            "session_id": "rs:1",
            "name": "clip.mp4",
            "kind": "file",
            "destination_root": "C:/Downloads",
            "created_at_ms": 1_700_000_000_000_i64,
            "state": "downloading",
            "content_path": "direct",
            "discovered_files": 1,
            "discovered_bytes": 1024,
            "published_files": 0,
            "published_bytes": 0,
            "completed_bytes": 512,
            "bytes_per_second": 256,
            "discovery_complete": true,
            "counters_exact": true,
            "can_pause": true
        }]
    }))
    .unwrap();

    let mut model = Model::default();
    model.reconcile(payload);
    assert!(model.has_active_receives());
    assert!(model.has_unfinished_work());
    let receive_session = model.receive_session.as_ref().unwrap();
    assert_eq!(receive_session.state, crate::ReceiveSessionState::Connected);
    assert!(receive_session.root_loaded);
    assert_eq!(receive_session.page_count, 1);
    assert!(!receive_session.has_more());
    assert!(!receive_session.has_pagination());
    let paged = crate::ReceiveSession {
        page_index: 0,
        page_count: 40,
        ..receive_session.clone()
    };
    assert!(paged.has_more());
    assert!(paged.has_pagination());
    let last_page = crate::ReceiveSession {
        page_index: 39,
        page_count: 40,
        ..receive_session.clone()
    };
    assert!(!last_page.has_more());
    assert!(last_page.has_pagination());
    assert!(!model.receive_session.as_ref().unwrap().is_in_subdirectory());
    assert_eq!(
        model
            .receive_session
            .as_ref()
            .unwrap()
            .current_canonical_path(),
        None
    );
    assert_eq!(
        model.receives[0].content_path,
        Some(crate::ReceiveContentPath::Direct)
    );
    assert_eq!(model.receives[0].progress_fraction(), Some(0.5));

    let done: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "sess-1",
        "revision": 2,
        "shares": [],
        "receives": [{
            "operation_id": "receive:1",
            "name": "clip.mp4",
            "kind": "file",
            "destination": "C:/Downloads/clip.mp4",
            "destination_root": "C:/Downloads",
            "state": "completed",
            "discovered_files": 1,
            "discovered_bytes": 1024,
            "published_files": 1,
            "published_bytes": 1024,
            "completed_bytes": 1024,
            "discovery_complete": true,
            "counters_exact": true,
            "can_dismiss": true
        }]
    }))
    .unwrap();
    model.reconcile(done);
    assert!(!model.has_active_receives());
    assert!(!model.has_unfinished_work());
    assert_eq!(model.receives[0].reveal_target(), "C:/Downloads/clip.mp4");
    assert_eq!(model.receives[0].progress_fraction(), Some(1.0));
}

#[test]
fn receive_progress_waits_for_complete_discovery_and_excludes_external_running() {
    let snap: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "sess-1",
        "revision": 1,
        "shares": [],
        "receives": [{
            "operation_id": "receive:discovering",
            "name": "photos",
            "kind": "directory",
            "destination_root": "C:/Downloads",
            "state": "downloading",
            "discovered_files": 12,
            "discovered_bytes": 10_000,
            "completed_bytes": 5_000,
            "discovery_complete": false,
            "can_pause": true
        }, {
            "operation_id": "retained:abc",
            "name": "cli-job",
            "kind": "file",
            "destination_root": "C:/Downloads",
            "state": "downloading",
            "retained": true,
            "external_running": true
        }]
    }))
    .unwrap();
    let mut model = Model::default();
    model.reconcile(snap);
    assert_eq!(model.receives[0].progress_fraction(), None);
    assert!(model.receives[0].is_active());
    assert!(!model.receives[1].is_active());
}

#[test]
fn receive_recovery_intent_and_reveal_eligibility() {
    use crate::{ReceiveItemFailure, ReceiveRecoveryIntent};

    let snap: Snapshot = serde_json::from_value(serde_json::json!({
        "session_id": "sess-1",
        "revision": 1,
        "shares": [],
        "receives": [
            {
                "operation_id": "rx-conflict-failed",
                "name": "doc.pdf",
                "kind": "file",
                "destination_root": "C:/Downloads",
                "state": "failed",
                "can_resume": true,
                "can_redownload": true,
                "error": {
                    "code": "receive_failed",
                    "engine_code": "checkpoint_revision_conflict",
                    "message": "conflict"
                }
            },
            {
                "operation_id": "rx-conflict-partial",
                "name": "folder",
                "kind": "directory",
                "destination_root": "C:/Downloads",
                "state": "partial",
                "published_files": 3,
                "can_resume": true,
                "can_redownload": true,
                "item_failures": [{ "path": "a.txt", "kind": "revision-conflict" }]
            },
            {
                "operation_id": "rx-drift-partial",
                "name": "photos",
                "kind": "directory",
                "destination_root": "C:/Downloads",
                "state": "partial",
                "published_files": 2,
                "has_source_drift": true,
                "can_resume": true,
                "can_redownload": true
            },
            {
                "operation_id": "rx-paused-folder",
                "name": "archive",
                "kind": "directory",
                "destination_root": "C:/Downloads",
                "state": "paused",
                "published_files": 4,
                "can_resume": true,
                "can_redownload": true
            },
            {
                "operation_id": "rx-paused-single",
                "name": "big.iso",
                "kind": "file",
                "destination_root": "C:/Downloads",
                "state": "paused",
                "published_files": 0,
                "continuation": "reopen_needed"
            },
            {
                "operation_id": "rx-done",
                "name": "done.zip",
                "kind": "file",
                "destination_root": "C:/Downloads",
                "state": "completed",
                "published_files": 1,
                "can_dismiss": true
            },
            {
                "operation_id": "rx-drift-exhausted",
                "name": "docs",
                "kind": "directory",
                "destination_root": "C:/Downloads",
                "state": "partial",
                "published_files": 3,
                "has_source_drift": true,
                "continuation": "source_changed",
                "can_resume": false,
                "can_redownload": false,
                "can_discard": true
            }
        ]
    }))
    .unwrap();

    let mut model = Model::default();
    model.reconcile(snap);
    let r = &model.receives;
    assert_eq!(r[0].recovery_intent(), ReceiveRecoveryIntent::Redownload);
    assert!(!r[0].can_reveal_output());

    assert_eq!(
        r[1].recovery_intent(),
        ReceiveRecoveryIntent::RedownloadOrRetry
    );
    assert_eq!(
        r[1].item_failures,
        vec![ReceiveItemFailure {
            path: "a.txt".into(),
            kind: "revision-conflict".into(),
        }]
    );
    assert!(r[1].can_reveal_output());

    assert_eq!(
        r[2].recovery_intent(),
        ReceiveRecoveryIntent::RetryOrRedownload
    );
    assert!(r[2].has_details());
    assert!(r[2].can_reveal_output());

    assert_eq!(r[3].recovery_intent(), ReceiveRecoveryIntent::Resume);
    assert!(r[3].can_reveal_output());

    assert_eq!(r[4].recovery_intent(), ReceiveRecoveryIntent::OpenLink);
    assert!(!r[4].can_reveal_output());

    assert_eq!(r[5].recovery_intent(), ReceiveRecoveryIntent::None);
    assert!(r[5].can_reveal_output());
    assert!(r[5].is_clearable_completed());

    assert_eq!(r[6].recovery_intent(), ReceiveRecoveryIntent::None);
    assert_eq!(r[6].continuation, ReceiveContinuation::SourceChanged);
    assert!(!r[6].has_reusable_progress());
    assert!(r[6].has_details());
    assert!(r[6].can_reveal_output());

    let mut omitted_only = r[5].clone();
    assert!(!omitted_only.has_details());
    omitted_only.omitted_item_failures = 2;
    assert!(omitted_only.has_details());
}

#[test]
fn account_refresh_keeps_independent_recovery_steps() {
    let mut model = Model {
        account_request: crate::AccountRequest::Pending {
            id: "refresh".into(),
            action: crate::AccountAction::Refresh,
        },
        ..Model::default()
    };
    let mut failed = snapshot(1, vec![]);
    failed.account = Some(
        serde_json::from_value(serde_json::json!({
            "status": {
                "selection": "selected", "account":"a", "credential":"b", "active": true, "state": "denied", "allowance": "stale",
                "remaining_bytes": 0, "remaining_priority_seconds": 0,
                "failure": {"code": "credential_revoked"}
            },
            "operation": {
                "id": "refresh", "state": "failed",
                "error": {"code": "credential_revoked", "storage": {"kind": "write_denied"}}
            }
        }))
        .unwrap(),
    );
    model.reconcile(failed);
    let crate::AccountRequest::Failed { error, .. } = model.account_request else {
        panic!("missing refresh failure");
    };
    assert_eq!(
        error.issue.code,
        crate::AccountFailureCode::CredentialRevoked
    );
    assert_eq!(
        error.issue.storage,
        Some(crate::AccountStorageFailure::WriteDenied)
    );
}
