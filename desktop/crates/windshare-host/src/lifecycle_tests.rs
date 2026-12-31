use crate::{
    AccountAction, AccountRequest, AccountView, Failure, Model, Operation, OperationState,
    PendingReceiveStart, PendingReceiveTarget, ProxyProblem, ReceiveTransfer, RelayAvailability,
    RelayStatus, Setup, SetupRequest, SetupRequestKind, Share,
};

#[test]
fn unfinished_work_includes_unacknowledged_creation_and_setup_cleanup() {
    let mut model = Model::default();
    assert!(!model.has_unfinished_work());
    model.operations.push(Operation {
        id: "selection".into(),
        paths: vec!["file".into()],
        state: OperationState::Submitting,
    });
    assert!(model.has_unfinished_work());
    let cases = [
        (
            "awaiting_configuration",
            serde_json::json!({
                "operation_id": "selection", "state": "awaiting_configuration",
                "blocking": { "reason": "configuration_required", "recovery": "configure" }
            }),
            false,
            false,
            true,
        ),
        (
            "awaiting_network",
            serde_json::json!({
                "operation_id": "selection", "state": "awaiting_network",
                "blocking": { "reason": "directory_unavailable", "recovery": "retry" }
            }),
            false,
            false,
            true,
        ),
        (
            "awaiting_authorization",
            serde_json::json!({
                "operation_id": "selection", "state": "awaiting_authorization",
                "authorization": { "kind": "official" }
            }),
            false,
            false,
            true,
        ),
        (
            "admitting",
            serde_json::json!({ "operation_id": "selection", "state": "admitting" }),
            false,
            false,
            true,
        ),
        (
            "preparing",
            serde_json::json!({
                "operation_id": "selection", "state": "preparing", "task_id": "engine:1"
            }),
            false,
            false,
            true,
        ),
        (
            "sharing",
            serde_json::json!({
                "operation_id": "selection", "state": "sharing", "task_id": "engine:1",
                "url": "https://example.test/s/1#key"
            }),
            false,
            false,
            true,
        ),
        (
            "stopping",
            serde_json::json!({ "operation_id": "selection", "state": "stopping" }),
            true,
            true,
            false,
        ),
        (
            "finished",
            serde_json::json!({
                "operation_id": "selection", "state": "finished",
                "result": { "outcome": "stopped", "stop_reason": "share_stopped" }
            }),
            false,
            true,
            false,
        ),
    ];
    for (state, payload, stopping, ended, unfinished_work) in cases {
        let share: Share = serde_json::from_value(payload).unwrap();
        assert_eq!(share.is_stopping(), stopping, "{state}");
        assert_eq!(share.is_ended(), ended, "{state}");
        model.operations[0].state = OperationState::Accepted(Box::new(share));
        assert_eq!(model.is_operation_ended("selection"), ended, "{state}");
        assert_eq!(model.has_unfinished_work(), unfinished_work, "{state}");
    }
    for state in ["running", "cancelling"] {
        model.setup = serde_json::from_value(serde_json::json!({
            "state": state, "id": "setup:1", "frontend_saved": true
        }))
        .unwrap();
        assert!(model.has_unfinished_work(), "{state}");
        assert!(model.setup.context().unwrap().frontend_saved);
    }
    model.setup = Setup::Idle;
    assert!(!model.has_unfinished_work());
}

#[test]
fn is_operation_ended_unifies_host_states_and_local_stop_fence() {
    let active_share: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "op:active",
        "state": "sharing",
        "task_id": "engine:1",
        "url": "https://example.test/s/1#key"
    }))
    .unwrap();
    let stopping_share: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "op:stopping",
        "state": "stopping"
    }))
    .unwrap();
    let finished_share: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "op:finished",
        "state": "finished",
        "result": { "outcome": "cancelled", "stop_reason": "cancelled" }
    }))
    .unwrap();

    let mut model = Model {
        operations: vec![
            Operation {
                id: "op:submitting".into(),
                paths: Vec::new(),
                state: OperationState::Submitting,
            },
            Operation {
                id: "op:rejected".into(),
                paths: Vec::new(),
                state: OperationState::Rejected(Failure::new("request_rejected", "bad selection")),
            },
            Operation {
                id: "op:active".into(),
                paths: Vec::new(),
                state: OperationState::Accepted(Box::new(active_share)),
            },
            Operation {
                id: "op:stopping".into(),
                paths: Vec::new(),
                state: OperationState::Accepted(Box::new(stopping_share)),
            },
            Operation {
                id: "op:finished".into(),
                paths: Vec::new(),
                state: OperationState::Accepted(Box::new(finished_share)),
            },
        ],
        ..Model::default()
    };

    assert!(!model.is_operation_ended(""));
    assert!(!model.is_operation_ended("op:missing"));
    assert!(!model.is_operation_ended("op:submitting"));
    assert!(!model.is_operation_ended("op:active"));
    assert!(model.is_operation_ended("op:rejected"));
    assert!(model.is_operation_ended("op:stopping"));
    assert!(model.is_operation_ended("op:finished"));

    model.mark_operation_stopping("op:submitting");
    model.mark_operation_stopping("op:active");
    assert!(model.is_operation_ended("op:submitting"));
    assert!(model.is_operation_ended("op:active"));
    assert!(!model.has_unfinished_work());

    model.clear_operation_stopping("op:active");
    assert!(!model.is_operation_ended("op:active"));
    assert!(model.has_unfinished_work());
}

#[test]
fn terminal_relay_admission_is_distinct_from_active_recovery() {
    let mut availability = RelayAvailability {
        available: 1,
        total: 2,
        terminal: 0,
        ever_ready: true,
        proxy_problem: None,
    };
    assert_eq!(availability.status(), RelayStatus::Available);
    availability.available = 0;
    assert_eq!(availability.status(), RelayStatus::Recovering);
    for problem in [ProxyProblem::Authentication, ProxyProblem::Certificate] {
        availability.proxy_problem = Some(problem);
        assert_eq!(availability.status(), RelayStatus::WaitingForProxy(problem));
    }
    availability.proxy_problem = None;
    availability.terminal = 2;
    assert_eq!(availability.status(), RelayStatus::Unavailable);
}

fn assert_unfinished(model: &Model, (shares, receives, setup, account): (bool, bool, bool, bool)) {
    let work = model.unfinished_work();
    let expected_any = shares || receives || setup || account;
    assert_eq!(
        (
            !work.is_empty(),
            model.has_unfinished_work(),
            work.has_shares(),
            work.has_receives(),
            work.has_setup(),
            work.has_account(),
        ),
        (expected_any, expected_any, shares, receives, setup, account),
        "unexpected unfinished work summary: {work:?}",
    );
}

#[test]
fn unfinished_work_classifies_shares_receives_setup_and_account_independently() {
    let mut model = Model::default();
    assert_unfinished(&model, (false, false, false, false));

    // Pending receive launch (unscoped or single-entry) with no host receives yet.
    model
        .pending_receive_starts
        .insert(1, PendingReceiveStart::Unscoped);
    assert_unfinished(&model, (false, true, false, false));
    model.pending_receive_starts.insert(
        1,
        PendingReceiveStart::Entry(PendingReceiveTarget {
            share_instance: "inst-a".into(),
            target_path: "clip.mp4".into(),
        }),
    );
    assert_unfinished(&model, (false, true, false, false));
    model.pending_receive_starts.clear();

    // Local setup command in flight with no shares or receives.
    model.setup_request = SetupRequest::Pending {
        id: "setup:1".into(),
        operation_id: String::new(),
        kind: SetupRequestKind::Configure,
    };
    assert_unfinished(&model, (false, false, true, false));
    model.setup_request = SetupRequest::Idle;

    // Authoritative host setup running with no shares or receives.
    model.setup = serde_json::from_value(serde_json::json!({
        "state": "running",
        "id": "setup:1"
    }))
    .unwrap();
    assert_unfinished(&model, (false, false, true, false));
    model.setup = Setup::Idle;

    // Account request pending with no shares or receives.
    model.account_request = AccountRequest::Pending {
        id: "account:1".into(),
        action: AccountAction::Register,
    };
    assert_unfinished(&model, (false, false, false, true));
    model.account_request = AccountRequest::Idle;

    // Authoritative host account operation running with no shares or receives.
    let account_view: AccountView = serde_json::from_value(serde_json::json!({
        "status": {
            "active": true,
            "selection": "selected", "account":"a", "credential":"b", "state": "ready",
            "allowance": "available",
            "remaining_bytes": 1024,
            "remaining_priority_seconds": 60
        },
        "operation": {
            "id": "account:2",
            "state": "running"
        }
    }))
    .unwrap();
    model.account = Some(account_view);
    assert_unfinished(&model, (false, false, false, true));

    // Combined active share, receive, setup, and account state.
    model.operations.push(Operation {
        id: "share:1".into(),
        paths: vec!["file".into()],
        state: OperationState::Submitting,
    });
    let receive: ReceiveTransfer = serde_json::from_value(serde_json::json!({
        "operation_id": "receive:1",
        "name": "clip.mp4",
        "destination_root": "C:/Downloads",
        "state": "downloading"
    }))
    .unwrap();
    model.receives.push(receive);
    model.setup_request = SetupRequest::Pending {
        id: "setup:2".into(),
        operation_id: String::new(),
        kind: SetupRequestKind::Configure,
    };
    assert_unfinished(&model, (true, true, true, true));
}
