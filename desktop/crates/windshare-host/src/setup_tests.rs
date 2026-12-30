use super::{
    ApprovalLimit, MountConfirmation, MountRepair, RelayOperation, Setup, SetupContext, SetupStep,
};
use crate::Model;

fn pairing(owner: &str) -> SetupContext {
    SetupContext {
        id: "setup:1".into(),
        operation_id: owner.into(),
        frontend_saved: false,
        relay_url: "https://relay.example".into(),
        relay_operation: Some(RelayOperation::AddProfile),
        relay_saved: false,
        removal: None,
    }
}

#[test]
fn only_an_available_confirmation_supplies_a_previous_address() {
    let mut repair = serde_json::json!({
        "reference": "mount-a", "address": "https://relay.example/é%2Fx",
        "kind": "credential", "selected": true, "confirmation": "identity_conflict"
    });
    let blocked: MountRepair = serde_json::from_value(repair.clone()).unwrap();
    assert_eq!(blocked.confirmation, MountConfirmation::IdentityConflict);

    repair["confirmation"] = "available".into();
    assert!(serde_json::from_value::<MountRepair>(repair.clone()).is_err());
    let address = "https://relay.example/%C3%A9/x";
    repair["previous"] = address.into();
    let available: MountRepair = serde_json::from_value(repair).unwrap();
    assert_eq!(
        available.confirmation,
        MountConfirmation::Available {
            previous: address.into()
        }
    );
}

#[test]
fn account_limit_keeps_the_same_pairing_awaiting_approval() {
    let step: SetupStep = serde_json::from_value(serde_json::json!({
        "kind": "awaiting_approval",
        "last_approval_limit": "account",
        "approval": {
            "verification_url": "https://console.example/approve",
            "user_code": "PAIR",
            "guest_available": false
        }
    }))
    .unwrap();
    assert!(matches!(
        step,
        SetupStep::AwaitingApproval {
            approval,
            last_approval_limit: Some(ApprovalLimit::Account),
            retrying: false,
        } if approval.user_code == "PAIR"
    ));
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
