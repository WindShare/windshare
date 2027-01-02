use super::*;
use crate::{Model, Operation, OperationState};
use std::sync::{Arc, Mutex, atomic::AtomicBool};

fn pending_create() -> (Shared, BTreeMap<u64, Request>) {
    let mut model = Model::default();
    model.operations.push(Operation {
        id: "selection".into(),
        paths: vec!["file.txt".into()],
        state: OperationState::Submitting,
    });
    let shared = Shared {
        model: Mutex::new(Arc::new(model)),
        endpoint: Mutex::new(None),
        closing: AtomicBool::new(false),
        account_view_visible: AtomicBool::new(false),
        updates: async_channel::bounded(1).0,
        wake: polling::Poller::new().unwrap(),
    };
    let pending = BTreeMap::from([(
        1,
        Request {
            id: "1".into(),
            command: Command::Create {
                operation_id: "selection".into(),
                paths: vec!["file.txt".into()],
            },
        },
    )]);
    (shared, pending)
}

#[test]
fn pickup_read_is_private_and_task_scoped() {
    use crate::{PickupAction, PickupReply};
    let (shared, mut pending) = pending_create();
    let original = Arc::clone(&shared.model.lock().unwrap());
    let (reply, result) = async_channel::bounded(1);
    let request = Request {
        id: "2".into(),
        command: Command::Pickup {
            operation_id: "selection".into(),
            task_id: "task:1".into(),
            pickup: PickupAction::Read { generation: 7 },
            reply,
        },
    };
    assert_eq!(
        serde_json::to_value(&request).unwrap(),
        serde_json::json!({
            "id":"2", "command":"pickup", "task_id":"task:1", "operation_id":"selection",
            "pickup": {"action":"read", "generation":7}
        })
    );
    pending.insert(2, request);
    receive(
        &shared,
        &mut pending,
        r#"{"version":1,"id":"3","pickup_code":"222222222"}"#,
    )
    .unwrap();
    assert!(result.is_empty());
    receive(
        &shared,
        &mut pending,
        r#"{"version":1,"id":"2","pickup_code":"001002003"}"#,
    )
    .unwrap();
    let Ok(PickupReply::Code(code)) = result.try_recv() else {
        panic!("missing code")
    };
    assert_eq!(code.grouped(), "001 002 003");
    assert!(pending.contains_key(&1));
    assert!(Arc::ptr_eq(&original, &shared.model.lock().unwrap()));
}

#[test]
fn relay_recovery_is_private_and_independent_of_foreground_setup() {
    let (shared, mut pending) = pending_create();
    let original = Arc::clone(&shared.model.lock().unwrap());
    let (reply, recovery) = async_channel::bounded(1);
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: Command::RelayRecovery { reply },
        },
    );
    let (reply, retry) = async_channel::bounded(1);
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: Command::RetryRelayRevocations {
                relay_url: "https://relay.example".into(),
                reply,
            },
        },
    );
    receive(
        &shared,
        &mut pending,
        r#"{"version":1,"id":"3","error":{"code":"setup_revocation_pending","message":"offline"}}"#,
    )
    .unwrap();
    assert!(retry.is_closed() && retry.is_empty());
    receive(&shared, &mut pending, r#"{"version":1,"id":"2","relay_recovery":{
        "relays":[{"relay_url":"https://relay.example","installation":{"attempt":"a","options":"replace"},"revocation_pending":true}],
        "damaged_records":["setup/bad.json"]
    }}"#).unwrap();
    let view = recovery.try_recv().unwrap();
    assert!(
        matches!(&view.relays[0].installation, Some(crate::InstallationOffer::Replace { attempt }) if attempt == "a")
    );
    assert!(view.relays[0].revocation_pending);
    assert_eq!(view.damaged_records, ["setup/bad.json"]);
    assert!(pending.contains_key(&1));
    assert!(Arc::ptr_eq(&original, &shared.model.lock().unwrap()));
}

#[test]
fn empty_control_frames_never_acknowledge_unanswered_commands() {
    let (shared, mut pending) = pending_create();
    receive(&shared, &mut pending, r#"{"version":1}"#).unwrap();
    assert_eq!(pending.len(), 1);
    receive(
        &shared,
        &mut pending,
        r#"{"version":1,"id":"1","snapshot":{"session_id":"session","revision":1,"shares":[]}}"#,
    )
    .unwrap();
    assert!(pending.is_empty());
    let accepted = Arc::clone(&shared.model.lock().unwrap());
    assert_eq!(accepted.revision, 1);
    receive(
        &shared,
        &mut pending,
        r#"{"version":1,"snapshot":{"session_id":"session","revision":1,"shares":[]}}"#,
    )
    .unwrap();
    assert!(Arc::ptr_eq(&accepted, &shared.model.lock().unwrap()));
}

#[test]
fn rejected_creation_settles_its_selection_instead_of_preparing_forever() {
    let (shared, mut pending) = pending_create();
    receive(&shared, &mut pending, r#"{"version":1,"id":"1","error":{"code":"request_rejected","message":"selection rejected"}}"#).unwrap();
    let model = shared.model.lock().unwrap();
    assert!(matches!(
        model.operations[0].state,
        OperationState::Rejected(_)
    ));
    assert_eq!(model.operations[0].error(), Some("selection rejected"));
    assert!(pending.is_empty());
}

#[test]
fn a_rejected_settings_submission_retains_its_own_failure() {
    let (shared, mut pending) = pending_create();
    shared.update(|draft| {
        let model = draft.write();
        model.account_request = crate::AccountRequest::Pending {
            id: "account:1".into(),
            action: crate::AccountAction::Refresh,
        };
        model.setup_request = crate::SetupRequest::Pending {
            id: "setup:2".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Configure,
        };
    });
    let commands = [
        Command::Account {
            operation_id: "account:99".into(),
            account: crate::AccountCommand::Refresh,
        },
        Command::Account {
            operation_id: "account:1".into(),
            account: crate::AccountCommand::Refresh,
        },
        Command::Configure {
            operation_id: String::new(),
            setup: crate::request::SetupInput {
                id: "setup:2".into(),
                ..Default::default()
            },
        },
        Command::Preferences,
    ];
    for (i, command) in commands.into_iter().enumerate() {
        let sequence = u64::try_from(i).unwrap() + 2;
        let id = sequence.to_string();
        pending.insert(
            sequence,
            Request {
                id: id.clone(),
                command,
            },
        );
        let code = match i {
            0 => "account_operation_limit",
            1 => "account_operation_busy",
            _ => "request_rejected",
        };
        let response = serde_json::json!({
            "version": 1,
            "id": id,
            "error": { "code": code, "message": id },
        });
        receive(&shared, &mut pending, &response.to_string()).unwrap();
        if i == 0 {
            assert!(shared.model.lock().unwrap().account_request.is_pending());
        }
    }
    let model = shared.model.lock().unwrap();
    assert_eq!(
        model.account_request,
        crate::AccountRequest::Rejected {
            id: "account:1".into(),
            action: crate::AccountAction::Refresh,
            error: crate::AccountSubmissionError::OperationBusy,
        }
    );
    assert_eq!(
        model.setup_request,
        crate::SetupRequest::Rejected {
            id: "setup:2".into(),
            error: crate::Failure::new("request_rejected", "4"),
        }
    );
    assert_eq!(
        model.setup_settlement("setup:2"),
        Some(crate::SetupSettlement::Failed(&crate::Failure::new(
            "request_rejected",
            "4"
        )))
    );
    assert_eq!(
        model
            .refresh_failures
            .get(&crate::RefreshSource::Preferences)
            .map(|error| error.message.as_str()),
        Some("5")
    );
}

#[test]
fn cancel_setup_tracks_running_snapshot_until_settlement() {
    let (shared, mut pending) = pending_create();
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: "share:a".into(),
            kind: crate::SetupRequestKind::Cancel {
                acknowledged: false,
            },
        };
    });
    let stale_snapshot = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 1,
            "shares": [],
            "setup": {
    "state":"running",
    "id":"setup:1", "operation_id":"share:a"
            }
        }
    });
    receive(&shared, &mut pending, &stale_snapshot.to_string()).unwrap();
    assert!(shared.model.lock().unwrap().setup_pending());
    assert_eq!(
        shared.model.lock().unwrap().setup_settlement("setup:1"),
        None
    );
    assert_eq!(
        shared.model.lock().unwrap().in_flight_setup_id("share:a"),
        Some("setup:1")
    );
    assert_eq!(
        shared.model.lock().unwrap().in_flight_setup_id("share:b"),
        None
    );

    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: Command::CancelSetup {
                setup_id: "setup:1".into(),
            },
        },
    );
    let cancelling = serde_json::json!({
        "version": 1,
        "id": "2",
        "snapshot": {
            "session_id": "session",
            "revision": 2,
            "shares": [],
            "setup": {
                "state": "cancelling",
                "id": "setup:1",
                "operation_id": "share:a"
            }
        }
    });
    receive(&shared, &mut pending, &cancelling.to_string()).unwrap();
    assert_eq!(
        shared.model.lock().unwrap().setup_request,
        crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: "share:a".into(),
            kind: crate::SetupRequestKind::Cancel { acknowledged: true },
        }
    );

    let settled = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 3,
            "shares": [],
            "setup": {
    "state":"cancelled",
                "id": "setup:1",
    "operation_id":"share:a"
            }
        }
    });
    receive(&shared, &mut pending, &settled.to_string()).unwrap();
    let model = shared.model.lock().unwrap();
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert!(!model.setup_pending());
    assert_eq!(
        model.setup_settlement("setup:1"),
        Some(crate::SetupSettlement::Cancelled)
    );
}

#[test]
fn terminal_failures_settle_acknowledged_cancel_without_reserving_setup() {
    let code = "setup_revocation_pending";
    let wire_problem = Some("proxy_auth");
    let expected_problem = Some(crate::SetupConnectionProblem::ProxyAuth);
    let (shared, mut pending) = pending_create();
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: "share:a".into(),
            kind: crate::SetupRequestKind::Cancel { acknowledged: true },
        };
    });
    let mut error_json = serde_json::json!({ "code": code, "message": "cleanup failed" });
    if let Some(problem) = wire_problem {
        error_json["connection_problem"] = serde_json::json!(problem);
    }
    let settled = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 1,
            "shares": [],
            "setup": {
                "state": "failed",
                "id": "setup:1",
                "operation_id": "share:a",
                "error": error_json
            }
        }
    });
    receive(&shared, &mut pending, &settled.to_string()).unwrap();
    let model = Arc::clone(&shared.model.lock().unwrap());
    assert!(!model.setup_pending());
    assert!(!model.unfinished_work().has_setup());
    assert!(!model.setup.busy());
    assert!(!model.can_cancel_setup("setup:1"));
    assert!(matches!(
        model.setup_settlement("setup:1"),
        Some(crate::SetupSettlement::Failed(error))
            if error.code == code && error.connection_problem == expected_problem
    ));
}

#[test]
fn cancel_setup_same_revision_reply_settles_against_authoritative_setup() {
    let cases = [
        (
            "finished",
            serde_json::json!({ "state": "finished", "id": "setup:1", "relay_saved": true }),
            Some(crate::SetupSettlement::Finished),
        ),
        (
            "cancelled",
            serde_json::json!({ "state": "cancelled", "id": "setup:1" }),
            Some(crate::SetupSettlement::Cancelled),
        ),
        (
            "superseded",
            serde_json::json!({ "state": "finished", "id": "setup:2" }),
            None,
        ),
    ];

    for (label, setup_json, expected) in cases {
        let shared = Shared {
            model: Mutex::new(Arc::new(Model::default())),
            endpoint: Mutex::new(None),
            closing: AtomicBool::new(false),
            account_view_visible: AtomicBool::new(false),
            updates: async_channel::bounded(1).0,
            wake: polling::Poller::new().unwrap(),
        };
        let mut pending = BTreeMap::new();
        let initial = serde_json::json!({
            "version": 1,
            "snapshot": {
                "session_id": "session",
                "revision": 5,
                "shares": [],
                "setup": setup_json,
            }
        });
        receive(&shared, &mut pending, &initial.to_string()).unwrap();
        shared.update(|draft| {
            draft.write().setup_request = crate::SetupRequest::Pending {
                id: "setup:1".into(),
                operation_id: String::new(),
                kind: crate::SetupRequestKind::Cancel {
                    acknowledged: false,
                },
            };
        });
        pending.insert(
            2,
            Request {
                id: "2".into(),
                command: Command::CancelSetup {
                    setup_id: "setup:1".into(),
                },
            },
        );
        let reply = serde_json::json!({
            "version": 1,
            "id": "2",
            "snapshot": {
                "session_id": "session",
                "revision": 5,
                "shares": [],
                "setup": setup_json,
            }
        });
        receive(&shared, &mut pending, &reply.to_string()).unwrap();
        let model = Arc::clone(&shared.model.lock().unwrap());
        assert_eq!(model.setup_request, crate::SetupRequest::Idle, "{label}");
        assert_eq!(model.setup_settlement("setup:1"), expected, "{label}");
        assert!(!model.setup_pending(), "{label}");
        assert!(!model.has_unfinished_work(), "{label}");
    }
}

#[test]
fn guest_setup_errors_route_through_setup_request_without_global_feedback() {
    let (shared, mut pending) = pending_create();
    let running = serde_json::json!({
        "version": 1,
        "snapshot": {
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
        }
    });
    receive(&shared, &mut pending, &running.to_string()).unwrap();
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Guest,
        };
    });
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: Command::GuestSetup {
                setup_id: "setup:1".into(),
            },
        },
    );
    let rejection = serde_json::json!({
        "version": 1,
        "id": "2",
        "error": { "code": "request_rejected", "message": "no guest approval is pending" }
    });
    receive(&shared, &mut pending, &rejection.to_string()).unwrap();
    {
        let model = shared.model.lock().unwrap();
        assert_eq!(model.action_events.latest(), None);
        assert_eq!(
            model.setup_request,
            crate::SetupRequest::Rejected {
                id: "setup:1".into(),
                error: crate::Failure::new("request_rejected", "no guest approval is pending"),
            }
        );
        assert_eq!(model.setup_settlement("setup:1"), None);
    }

    // A late GuestSetup error after Cancel took ownership must neither clobber Cancel nor emit an action event.
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Cancel {
                acknowledged: false,
            },
        };
    });
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: Command::GuestSetup {
                setup_id: "setup:1".into(),
            },
        },
    );
    let late_error = serde_json::json!({
        "version": 1,
        "id": "3",
        "error": { "code": "request_rejected", "message": "no guest approval is pending" }
    });
    receive(&shared, &mut pending, &late_error.to_string()).unwrap();
    let model = shared.model.lock().unwrap();
    assert_eq!(model.action_events.latest(), None);
    assert_eq!(
        model.setup_request,
        crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Cancel {
                acknowledged: false,
            },
        }
    );
}

#[test]
fn guest_setup_pending_clears_when_approval_clears_or_setup_is_superseded() {
    let (shared, mut pending) = pending_create();
    let open = serde_json::json!({
        "version": 1,
        "snapshot": {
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
        }
    });
    receive(&shared, &mut pending, &open.to_string()).unwrap();
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Guest,
        };
    });

    // Unrelated snapshot while guest_available is still true keeps Pending(Guest).
    let still_open = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 2,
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
        }
    });
    receive(&shared, &mut pending, &still_open.to_string()).unwrap();
    assert!(shared.model.lock().unwrap().setup_pending());

    // Once host clears approval (guest_available: false), Pending(Guest) clears cleanly.
    let cleared = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 3,
            "shares": [],
            "setup": {
                "state": "running",
                "id": "setup:1",
                "step": {"kind": "guest"},
                "relay_url": "https://relay.example"
            }
        }
    });
    receive(&shared, &mut pending, &cleared.to_string()).unwrap();
    assert_eq!(
        shared.model.lock().unwrap().setup_request,
        crate::SetupRequest::Idle
    );

    // Superseded setup ID also clears Pending(Guest) immediately.
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Guest,
        };
    });
    let superseded = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 4,
            "shares": [],
            "setup": { "state": "finished", "id": "setup:2", "relay_saved": true }
        }
    });
    receive(&shared, &mut pending, &superseded.to_string()).unwrap();
    assert_eq!(
        shared.model.lock().unwrap().setup_request,
        crate::SetupRequest::Idle
    );
}

#[test]
fn guest_setup_same_revision_reply_clears_pending_state() {
    let shared = Shared {
        model: Mutex::new(Arc::new(Model::default())),
        endpoint: Mutex::new(None),
        closing: AtomicBool::new(false),
        account_view_visible: AtomicBool::new(false),
        updates: async_channel::bounded(1).0,
        wake: polling::Poller::new().unwrap(),
    };
    let mut pending = BTreeMap::new();
    let finished = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session",
            "revision": 4,
            "shares": [],
            "setup": { "state": "finished", "id": "setup:1", "relay_saved": true }
        }
    });
    receive(&shared, &mut pending, &finished.to_string()).unwrap();
    shared.update(|draft| {
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: crate::SetupRequestKind::Guest,
        };
    });
    pending.insert(
        4,
        Request {
            id: "4".into(),
            command: Command::GuestSetup {
                setup_id: "setup:1".into(),
            },
        },
    );
    let same_rev_reply = serde_json::json!({
        "version": 1,
        "id": "4",
        "snapshot": {
            "session_id": "session",
            "revision": 4,
            "shares": [],
            "setup": { "state": "finished", "id": "setup:1", "relay_saved": true }
        }
    });
    receive(&shared, &mut pending, &same_rev_reply.to_string()).unwrap();
    let model = Arc::clone(&shared.model.lock().unwrap());
    assert_eq!(model.setup_request, crate::SetupRequest::Idle);
    assert!(!model.setup_pending());
    assert!(!model.has_unfinished_work());
}

#[test]
fn supershare_rejection_logs_sanitized_reason_and_skips_model_write_when_stale() {
    use crate::{
        RedemptionStatus,
        supershare::{
            SuperShareInput,
            tests::{assert_no_secrets, capture_events, test_controller},
        },
    };

    const CODE: &str = "WS-PRIVATE-TEST-CODE";
    const KEY: &str = "abcdef0123456789abcdef0123456789";

    let (controller, receiver) = test_controller();
    let op_id = controller
        .redeem_supershare_code(CODE.into(), KEY.into())
        .unwrap();
    let command = receiver.try_recv().unwrap();
    let mut pending = BTreeMap::from([(
        2,
        Request {
            id: "2".into(),
            command,
        },
    )]);

    let events = capture_events(|| {
        let reply = serde_json::json!({
            "version": 1,
            "id": "2",
            "error": { "code": "request_rejected", "message": "stale or conflicting SuperShare operation" }
        });
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    });
    assert!(pending.is_empty());
    assert_no_secrets(&events, CODE, KEY);
    assert_eq!(controller.model().action_events.latest(), None);
    assert_eq!(
        controller.model().supershare_request.result(&op_id),
        Some(RedemptionStatus::Unavailable)
    );
    assert!(events.iter().any(|event| {
        event.level == tracing::Level::WARN
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_rejected")
            && event.fields.get("operation_id").map(String::as_str) == Some(op_id.as_str())
            && event.fields.get("error_code").map(String::as_str) == Some("request_rejected")
            && event.fields.get("reason").map(String::as_str)
                == Some("stale or conflicting SuperShare operation")
            && event.fields.get("pending").map(String::as_str) == Some("true")
    }));

    // Stale rejection must neither clone Model nor leak any echoed secret.
    let before = controller.model();
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: Command::RedeemSupershareCode {
                operation_id: "supershare:stale".into(),
                supershare: SuperShareInput {
                    code: CODE.into(),
                    idempotency_key: KEY.into(),
                },
            },
        },
    );
    let events = capture_events(|| {
        let reply = serde_json::json!({
            "version": 1,
            "id": "3",
            "error": { "code": "request_rejected", "message": format!("bad {CODE}") }
        });
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    });
    assert_no_secrets(&events, CODE, KEY);
    assert!(Arc::ptr_eq(&before, &controller.model()));
    assert!(events.iter().any(|event| {
        event.level == tracing::Level::WARN
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_rejected")
            && event.fields.get("reason").map(String::as_str) == Some("redacted")
            && event.fields.get("pending").map(String::as_str) == Some("false")
    }));
}

#[test]
fn supershare_stale_rejection_preserves_newer_pending_request_and_redacts_key() {
    use crate::supershare::{
        SuperShareInput,
        tests::{assert_no_secrets, capture_events, test_controller},
    };

    const CODE: &str = "WS-PRIVATE-TEST-CODE";
    const KEY: &str = "abcdef0123456789abcdef0123456789";

    let (controller, receiver) = test_controller();
    let active_id = controller
        .redeem_supershare_code(CODE.into(), KEY.into())
        .unwrap();
    let _ = receiver.try_recv().unwrap();
    let before = controller.model();

    let mut pending = BTreeMap::from([(
        4,
        Request {
            id: "4".into(),
            command: Command::RedeemSupershareCode {
                operation_id: "supershare:stale".into(),
                supershare: SuperShareInput {
                    code: CODE.into(),
                    idempotency_key: KEY.into(),
                },
            },
        },
    )]);
    let events = capture_events(|| {
        let reply = serde_json::json!({
            "version": 1,
            "id": "4",
            "error": { "code": "request_rejected", "message": format!("bad key {KEY}") }
        });
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    });
    assert!(pending.is_empty());
    assert_no_secrets(&events, CODE, KEY);
    assert!(Arc::ptr_eq(&before, &controller.model()));
    assert_eq!(controller.model().action_events.latest(), None);
    assert_eq!(
        controller.model().supershare_request.pending_id(),
        Some(active_id.as_str())
    );
    assert_eq!(
        controller.model().supershare_request.result(&active_id),
        None
    );
    assert!(events.iter().any(|event| {
        event.level == tracing::Level::WARN
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_rejected")
            && event.fields.get("reason").map(String::as_str) == Some("redacted")
            && event.fields.get("pending").map(String::as_str) == Some("false")
    }));
}

#[test]
fn supershare_replay_ack_after_settled_snapshot_clears_pending_without_rewrite() {
    use crate::{RedemptionStatus, SuperSharePlan, supershare::tests::test_controller};

    let (controller, receiver) = test_controller();
    let op_id = controller
        .redeem_supershare_code("WS-CODE-1".into(), "1".repeat(32))
        .unwrap();
    let command = receiver.try_recv().unwrap();
    let mut pending = BTreeMap::from([(
        1,
        Request {
            id: "1".into(),
            command,
        },
    )]);
    let receipt = serde_json::json!({
        "operation_id": op_id,
        "state": "succeeded",
        "plan": "long_term"
    });

    // Reconnect snapshot already settled the redemption before the replayed command's ack arrives.
    let initial = serde_json::json!({
        "version": 1,
        "snapshot": { "session_id": "session-1", "revision": 2, "shares": [], "supershare_redemption": receipt }
    });
    receive(&controller.shared, &mut pending, &initial.to_string()).unwrap();
    assert_eq!(pending.len(), 1);
    let settled = controller.model();
    assert_eq!(
        settled.supershare_request.result(&op_id),
        Some(RedemptionStatus::Succeeded {
            plan: SuperSharePlan::LongTerm,
        })
    );

    let replay_ack = serde_json::json!({
        "version": 1,
        "id": "1",
        "snapshot": { "session_id": "session-1", "revision": 2, "shares": [], "supershare_redemption": receipt }
    });
    receive(&controller.shared, &mut pending, &replay_ack.to_string()).unwrap();
    assert!(pending.is_empty());
    assert!(Arc::ptr_eq(&settled, &controller.model()));
}

#[test]
fn supershare_pre_admission_snapshot_keeps_pending_until_settled() {
    use crate::{RedemptionStatus, supershare::tests::test_controller};

    let (controller, receiver) = test_controller();
    let op_id = controller
        .redeem_supershare_code("WS-CODE-2".into(), "2".repeat(32))
        .unwrap();
    let command = receiver.try_recv().unwrap();
    let mut pending = BTreeMap::from([(
        2,
        Request {
            id: "2".into(),
            command,
        },
    )]);

    let pre_admission = serde_json::json!({
        "version": 1,
        "snapshot": { "session_id": "session-1", "revision": 1, "shares": [] }
    });
    receive(&controller.shared, &mut pending, &pre_admission.to_string()).unwrap();
    assert_eq!(
        controller.model().supershare_request.pending_id(),
        Some(op_id.as_str())
    );

    let running_ack = serde_json::json!({
        "version": 1,
        "id": "2",
        "snapshot": {
            "session_id": "session-1",
            "revision": 2,
            "shares": [],
            "supershare_redemption": { "operation_id": op_id, "state": "running" }
        }
    });
    receive(&controller.shared, &mut pending, &running_ack.to_string()).unwrap();
    assert!(pending.is_empty());
    assert_eq!(controller.model().supershare_request.result(&op_id), None);

    let rate_limited = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session-1",
            "revision": 3,
            "shares": [],
            "supershare_redemption": { "operation_id": op_id, "state": "rate_limited" }
        }
    });
    receive(&controller.shared, &mut pending, &rate_limited.to_string()).unwrap();
    assert_eq!(
        controller.model().supershare_request.result(&op_id),
        Some(RedemptionStatus::RateLimited {
            retry_after_seconds: 0,
        })
    );
}

#[test]
fn rejected_stop_and_cancel_clear_stop_fence_without_task_lookup() {
    use crate::{StopKind, StopOutcome, supershare::tests::test_controller};

    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    let deliver = |pending: &mut BTreeMap<u64, Request>, payload: serde_json::Value| {
        receive(&controller.shared, pending, &payload.to_string()).unwrap();
    };
    deliver(
        &mut pending,
        serde_json::json!({
            "version": 1,
            "snapshot": {
                "session_id": "session-1", "revision": 1,
                "shares": [{
                    "operation_id": "op:live", "state": "sharing",
                    "task_id": "engine:1", "url": "https://example.test/s/1#key"
                }]
            }
        }),
    );

    assert_eq!(
        controller.stop_operation("op:live"),
        StopOutcome::Queued(StopKind::Stop)
    );
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(controller.model().is_operation_stopping("op:live"));
    assert!(!controller.model().has_unfinished_work());

    // Drop task_id via a non-ended transition before Stop's error reply arrives.
    deliver(
        &mut pending,
        serde_json::json!({
            "version": 1,
            "snapshot": {
                "session_id": "session-1", "revision": 2,
                "shares": [{
                    "operation_id": "op:live", "state": "awaiting_network",
                    "blocking": { "reason": "selected_relays_unavailable", "recovery": "retry" }
                }]
            }
        }),
    );
    assert!(controller.model().is_operation_stopping("op:live"));

    for (id, expected_kind, message) in [
        (1_u64, None, "share task not found"),
        (2_u64, Some(StopKind::Cancel), "cancel failed"),
    ] {
        if let Some(kind) = expected_kind {
            assert_eq!(
                controller.stop_operation("op:live"),
                StopOutcome::Queued(kind)
            );
            pending.insert(
                id,
                Request {
                    id: id.to_string(),
                    command: receiver.try_recv().unwrap(),
                },
            );
            assert!(controller.model().is_operation_stopping("op:live"));
        }
        deliver(
            &mut pending,
            serde_json::json!({
                "version": 1, "id": id.to_string(),
                "error": { "code": "request_rejected", "message": message }
            }),
        );
        let model = controller.model();
        assert!(!model.is_operation_stopping("op:live"));
        assert!(model.stopping_operations.is_empty());
        assert!(model.has_unfinished_work());
        assert_eq!(
            model
                .action_events
                .latest()
                .unwrap()
                .result
                .as_ref()
                .err()
                .map(|e| e.failure.message.as_str()),
            Some(message)
        );
    }
}
