use super::{RelayOperation, Setup, SetupContext, SetupStep};
use crate::Model;

fn pairing(owner: &str) -> SetupContext {
    SetupContext {
        id: "setup:1".into(),
        operation_id: owner.into(),
        frontend_saved: false,
        relay_url: "https://relay.example".into(),
        relay_operation: Some(RelayOperation::AddProfile),
        relay_saved: false,
        relay_removed: false,
    }
}

#[test]
fn key_advice_is_independent_of_the_error_code() {
    for suggested in [false, true] {
        let mut snapshot = serde_json::json!({
            "state": "failed",
            "id": "setup:1",
            "error": { "code": "setup_timeout", "message": "timeout" }
        });
        if suggested {
            snapshot["suggest_access_key"] = true.into();
        }
        let setup: Setup = serde_json::from_value(snapshot).unwrap();
        assert!(matches!(
            setup,
            Setup::Failed {
                suggest_access_key,
                ..
            } if suggest_access_key == suggested
        ));
        assert!(!setup.busy());
        assert!(setup.is_settled());
    }
}

#[test]
fn active_setup_and_unsettled_cancellation_block_quit_and_other_shares() {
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
        ] {
            assert!(setup.busy());
            assert!(!setup.is_settled());
            assert_eq!(setup.configuration_blocker_for("share:b"), Some(&context));
            assert!(setup.configuration_blocker_for(owner).is_none());
            assert!(setup.configuration_blocker_for("").is_none());
            let model = Model {
                setup,
                ..Model::default()
            };
            assert!(model.unfinished_work().has_setup());
        }
    }
}
