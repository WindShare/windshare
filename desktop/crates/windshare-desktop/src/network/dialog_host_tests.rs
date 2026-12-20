use super::{RelayAction, SetupPage, keeps_in_flight, relay_action_for};
use windshare_host::{
    Failure, Model, RelayOperation, Setup, SetupContext, SetupRecovery, SetupRequest,
    SetupRequestKind, SetupStep,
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
fn relay_action_blocks_resubmitting_same_relay_in_recovery_cancel() {
    let ctx = global_context("setup:30");
    let cancel_setup = Setup::Failed {
        context: ctx.clone(),
        recovery: Some(SetupRecovery::Cancel),
        suggest_access_key: false,
        error: failure("settings changed"),
    };
    let page = SetupPage::Relay(RelayOperation::AddProfile);

    // Same relay must be cancelled first, with or without an access key.
    assert_eq!(
        relay_action_for(&cancel_setup, "", page, &ctx.relay_url, ""),
        RelayAction::CancelFirst
    );
    assert_eq!(
        relay_action_for(&cancel_setup, "", page, &ctx.relay_url, "manual-key"),
        RelayAction::CancelFirst
    );
    // Changing to another relay or operation remains submittable.
    assert_eq!(
        relay_action_for(
            &cancel_setup,
            "",
            page,
            "https://other.invalid",
            "manual-key"
        ),
        RelayAction::Connect
    );
    assert_eq!(
        relay_action_for(
            &cancel_setup,
            "",
            SetupPage::Relay(RelayOperation::AuthorizeDevice),
            &ctx.relay_url,
            ""
        ),
        RelayAction::Connect
    );

    // Paused Continue / Replace pairings still offer ReplacePairing when a key is entered.
    for recovery in [SetupRecovery::Continue, SetupRecovery::Replace] {
        let resumable = Setup::Failed {
            context: ctx.clone(),
            recovery: Some(recovery),
            suggest_access_key: false,
            error: failure("paused"),
        };
        assert_eq!(
            relay_action_for(&resumable, "", page, &ctx.relay_url, ""),
            RelayAction::Connect
        );
        assert_eq!(
            relay_action_for(&resumable, "", page, &ctx.relay_url, "manual-key"),
            RelayAction::ReplacePairing("setup:30".into())
        );
    }
}

#[test]
fn keeps_in_flight_releases_paused_and_cleared_setups_while_tracking_active_work() {
    let ctx = global_context("setup:40");
    let pending = Model {
        setup_request: SetupRequest::Pending {
            id: "setup:40".into(),
            operation_id: String::new(),
            kind: SetupRequestKind::Configure,
        },
        ..Model::default()
    };
    assert!(keeps_in_flight(&pending, "setup:40"));

    for active in [
        Setup::Running {
            context: ctx.clone(),
            step: SetupStep::Discovering,
        },
        Setup::Cancelling {
            context: ctx.clone(),
        },
        Setup::CancelFailed {
            context: ctx.clone(),
            error: failure("cancel failed"),
        },
        Setup::Failed {
            context: ctx.clone(),
            recovery: Some(SetupRecovery::RetryCancel),
            suggest_access_key: false,
            error: failure("retry cancel"),
        },
    ] {
        let model = Model {
            setup: active,
            ..Model::default()
        };
        assert!(keeps_in_flight(&model, "setup:40"));
        assert!(!keeps_in_flight(&model, "setup:other"));
    }

    for released in [
        Setup::Idle,
        Setup::Failed {
            context: ctx.clone(),
            recovery: Some(SetupRecovery::Continue),
            suggest_access_key: false,
            error: failure("paused"),
        },
        Setup::Failed {
            context: ctx,
            recovery: Some(SetupRecovery::Cancel),
            suggest_access_key: false,
            error: failure("settings changed"),
        },
    ] {
        let model = Model {
            setup: released,
            ..Model::default()
        };
        assert!(!keeps_in_flight(&model, "setup:40"));
    }
}
