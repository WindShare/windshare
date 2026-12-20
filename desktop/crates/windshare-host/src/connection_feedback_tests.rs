use super::*;
use crate::{HostAction, RefreshSource, supershare::tests::test_controller};
use serde_json::json;

#[test]
fn redownload_confirmation_follows_its_request_even_when_the_same_row_is_reused() {
    let (controller, receiver) = test_controller();
    let original = crate::TransferLaunch::from_receive("task", "rs:1");
    let later = crate::TransferLaunch::from_receive("task", "rs:2");
    for (id, launch) in [(1, original.clone()), (2, later.clone())] {
        assert!(controller.receive_redownload(
            launch,
            crate::DiscardIntent::if_no_progress("checkpoint".into()),
            None,
        ));
        let mut pending = BTreeMap::from([(
            id,
            Request {
                id: id.to_string(),
                command: receiver.try_recv().unwrap(),
            },
        )]);
        let ack = json!({"version":1, "id":id.to_string()});
        receive(&controller.shared, &mut pending, &ack.to_string()).unwrap();
    }
    let model = controller.model();
    let events = &model.action_events;
    assert_eq!(events.redownload_launch("1", "task"), original);
    assert_eq!(events.redownload_launch("2", "task"), later);
    assert_eq!(
        events.redownload_launch("1", "other"),
        crate::TransferLaunch::from_transfers("other")
    );
    assert_eq!(
        events.redownload_launch("unknown", "task"),
        crate::TransferLaunch::from_transfers("task")
    );
}

#[test]
fn only_the_matching_reply_clears_a_refresh_failure_even_without_a_new_revision() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    let snapshot = json!({"session_id":"session-1","revision":1,"shares":[],
        "retained_scan_error":{"code":"retained_scan_failed","message":"denied"}});
    let mut deliver = |id: u64, reply: serde_json::Value| {
        let mut reply = reply;
        reply["version"] = json!(1);
        if id != 0 {
            reply["id"] = json!(id.to_string());
            pending.insert(
                id,
                Request {
                    id: id.to_string(),
                    command: receiver.try_recv().unwrap(),
                },
            );
        }
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    };
    deliver(0, json!({"snapshot":snapshot}));
    assert!(
        controller
            .model()
            .refresh_failures
            .contains_key(&RefreshSource::RetainedScan)
    );
    let unavailable = json!({"error":{"code":"settings_unavailable","message":"denied"}});
    controller.refresh_preferences();
    deliver(1, unavailable.clone());
    assert!(controller.receive_refresh_retained("root".into()));
    deliver(2, unavailable.clone());
    let failed = controller.model();
    assert_eq!(failed.refresh_failures.active().len(), 3);
    assert!(failed.action_events.latest().is_none());

    controller.refresh_preferences();
    assert!(std::sync::Arc::ptr_eq(&failed, &controller.model()));
    deliver(3, unavailable);
    assert!(std::sync::Arc::ptr_eq(&failed, &controller.model()));
    assert!(controller.receive_clear_completed());
    deliver(4, json!({"snapshot":snapshot}));
    assert_eq!(controller.model().refresh_failures, failed.refresh_failures);
    assert!(controller.receive_refresh_retained("root".into()));
    deliver(5, json!({"snapshot":snapshot}));
    assert!(
        controller
            .model()
            .refresh_failures
            .contains_key(&RefreshSource::Preferences)
    );
    controller.refresh_preferences();
    deliver(6, json!({"snapshot":snapshot}));
    let confirmed = controller.model();
    assert_eq!(confirmed.refresh_failures.active().len(), 1);
    assert!(
        confirmed
            .refresh_failures
            .contains_key(&RefreshSource::RetainedScan)
    );
    deliver(
        0,
        json!({"snapshot":{"session_id":"session-1","revision":2,"shares":[]}}),
    );
    assert!(controller.model().refresh_failures.is_empty());
    assert_eq!(controller.model().action_events, confirmed.action_events);
}

#[test]
fn account_view_failure_identity_survives_progress_but_not_recovery() {
    let (controller, _) = test_controller();
    let mut pending = BTreeMap::new();
    let submit_view = |id: u64, visible: bool| {
        let mut pending = BTreeMap::from([(
            id,
            Request {
                id: id.to_string(),
                command: Command::SetAccountView {
                    account_view_visible: visible,
                },
            },
        )]);
        let mut reply = json!({"version":1, "id":id.to_string()});
        if visible {
            reply["error"] = json!({"code":"request_rejected","message":"unavailable"});
        }
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    };
    let failure_id = || {
        let model = controller.model();
        let (source, failure) = model.refresh_failures.active().next().unwrap();
        assert_eq!(source, RefreshSource::AccountView);
        failure.id
    };
    submit_view(1, true);
    let first = failure_id();
    let progress =
        json!({"version":1,"snapshot":{"session_id":"session-1","revision":1,"shares":[]}});
    receive(&controller.shared, &mut pending, &progress.to_string()).unwrap();
    assert_eq!(first, failure_id());
    submit_view(2, false);
    assert!(controller.model().refresh_failures.is_empty());
    submit_view(3, true);
    assert_ne!(first, failure_id());
    assert!(controller.model().action_events.latest().is_none());
}

#[test]
fn feedback_follows_acknowledgements_once_across_coalesced_updates() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    let before = controller.model();
    for id in 1..=3 {
        assert!(controller.receive_pause("transfer"));
        pending.insert(
            id,
            Request {
                id: id.to_string(),
                command: receiver.try_recv().unwrap(),
            },
        );
    }
    assert!(controller.model().action_events.latest().is_none());
    let reject = |id: &str| {
        json!({"version":1,"id":id,"error":{"code":"conflict","message":"busy"}}).to_string()
    };
    for id in ["1", "1", "2"] {
        receive(&controller.shared, &mut pending, &reject(id)).unwrap();
    }
    let failed = controller.model();
    let events = failed
        .action_events
        .since(&before.action_events)
        .collect::<Vec<_>>();
    assert_eq!(events.len(), 2);
    assert!(events[1].sequence > events[0].sequence);
    assert!(
        events
            .iter()
            .all(|e| e.action == HostAction::Pause("transfer".into()) && e.result.is_err())
    );
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"3"}"#,
    )
    .unwrap();
    let recovered = controller.model();
    let mut changes = recovered.action_events.since(&failed.action_events);
    let success = changes.next().unwrap();
    assert!(success.action.same_workflow(&events[1].action));
    assert!(success.result.is_ok());
    assert!(changes.next().is_none());
}
#[test]
fn account_retry_has_distinct_feedback_without_changing_the_control_protocol() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    controller.reload_account_selection();
    controller.retry_account_selection();
    controller.retry_account_selection();
    for id in 1_u64..=3 {
        let command = receiver.try_recv().unwrap();
        assert_eq!(
            serde_json::to_value(&command).unwrap(),
            json!({"command":"reload_account_selection"})
        );
        pending.insert(
            id,
            Request {
                id: id.to_string(),
                command,
            },
        );
    }
    for id in ["1", "2"] {
        let reply =
            json!({"version":1, "id":id, "error":{"code":"denied","message":"unavailable"}});
        receive(&controller.shared, &mut pending, &reply.to_string()).unwrap();
    }
    let failed = controller.model();
    assert!(
        failed
            .refresh_failures
            .contains_key(&RefreshSource::AccountSelection)
    );
    assert_eq!(failed.action_events.sequence(), 1);
    assert_eq!(
        failed.action_events.latest().unwrap().action,
        HostAction::RetryAccountSelection
    );
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"3"}"#,
    )
    .unwrap();
    assert!(controller.model().refresh_failures.is_empty());
    assert!(
        controller
            .model()
            .action_events
            .latest()
            .unwrap()
            .result
            .is_ok()
    );
}
