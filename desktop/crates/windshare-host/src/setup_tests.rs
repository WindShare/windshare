use super::{RelayOperation, Setup, SetupContext, SetupRecovery, SetupStep};
use crate::{Failure, Model};

fn pairing(owner: &str) -> SetupContext {
    SetupContext {
        id: "setup:1".into(),
        operation_id: owner.into(),
        frontend_saved: false,
        relay_url: "https://relay.example".into(),
        relay_operation: Some(RelayOperation::AddProfile),
        relay_saved: false,
        relay_removed: false,
        isolated_records: 0,
    }
}

#[test]
fn key_advice_is_independent_of_the_recovery_action_and_error_code() {
    for suggested in [false, true] {
        let mut snapshot = serde_json::json!({
            "state": "failed",
            "id": "setup:1",
            "recovery": "restart",
            "error": { "code": "setup_timeout", "message": "timeout" }
        });
        if suggested {
            snapshot["suggest_access_key"] = true.into();
        }
        let setup: Setup = serde_json::from_value(snapshot).unwrap();
        assert!(matches!(
            setup,
            Setup::Failed {
                recovery: Some(SetupRecovery::Restart),
                suggest_access_key,
                ..
            } if suggest_access_key == suggested
        ));
        assert!(setup.can_configure());
        assert!(setup.resumable_pairing().is_none());
    }
}

#[test]
fn paused_pairing_remains_recoverable_without_blocking_another_share() {
    for owner in ["share:a", ""] {
        let context = pairing(owner);
        let model = Model {
            setup: Setup::Failed {
                context: context.clone(),
                recovery: Some(SetupRecovery::Continue),
                suggest_access_key: false,
                error: Failure::new("setup_failed", "offline"),
            },
            ..Model::default()
        };

        assert!(model.setup.configuration_blocker_for("share:b").is_none());
        assert_eq!(model.setup.resumable_pairing(), Some(&context));
        assert!(model.can_cancel_current_setup());
        assert!(model.unfinished_work().has_setup());
    }
}

#[test]
fn active_setup_and_unsettled_cancellation_block_only_other_shares() {
    for owner in ["share:a", ""] {
        let context = pairing(owner);
        for setup in [
            Setup::Running {
                context: context.clone(),
                step: SetupStep::Installing { retrying: true },
            },
            Setup::Cancelling {
                context: context.clone(),
            },
            Setup::CancelFailed {
                context: context.clone(),
                error: Failure::new("setup_cancel_failed", "offline"),
            },
            Setup::Failed {
                context: context.clone(),
                recovery: Some(SetupRecovery::RetryCancel),
                suggest_access_key: false,
                error: Failure::new("setup_cancel_failed", "offline"),
            },
        ] {
            assert_eq!(setup.configuration_blocker_for("share:b"), Some(&context));
            assert!(setup.configuration_blocker_for(owner).is_none());
            assert!(setup.configuration_blocker_for("").is_none());
        }
    }
}
