use crate::{
    Failure, Model, Operation, OperationState, RelayAvailability, RelayStatus, Setup, Share,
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
    for state in ["running", "cancelling", "cancel_failed"] {
        model.setup = serde_json::from_value(serde_json::json!({
            "state": state, "id": "setup:1", "frontend_saved": true,
            "error": { "code": "setup_cancel_failed", "message": "offline" }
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
    };
    assert_eq!(availability.status(), RelayStatus::Available);
    availability.available = 0;
    assert_eq!(availability.status(), RelayStatus::Recovering);
    availability.terminal = 2;
    assert_eq!(availability.status(), RelayStatus::Unavailable);
}
