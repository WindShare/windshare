use super::{ApprovalLimit, RelayOperation, Setup, SetupContext, SetupRecovery, SetupStep};
use crate::{
    Completion, Failure, Model, Operation, OperationState, Outcome, Share, ShareState, StopReason,
};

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
fn account_limit_keeps_the_same_pairing_awaiting_approval() {
    let step: SetupStep = serde_json::from_value(serde_json::json!({
        "kind": "awaiting_approval",
        "last_approval_limit": "account",
        "approval": {
            "source": "resumed",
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
fn paused_pairing_remains_recoverable_without_blocking_quit_or_other_shares() {
    for owner in ["share:a", ""] {
        let context = pairing(owner);
        for recovery in [Some(SetupRecovery::Continue), Some(SetupRecovery::Cancel)] {
            let model = Model {
                setup: Setup::Failed {
                    context: context.clone(),
                    recovery,
                    suggest_access_key: false,
                    error: Failure::new("setup_failed", "offline"),
                },
                ..Model::default()
            };

            assert!(model.setup.is_paused_pairing(), "{recovery:?}");
            assert!(!model.setup.has_active_work(), "{recovery:?}");
            assert!(!model.setup.is_settled(), "{recovery:?}");
            assert!(model.setup.can_configure(), "{recovery:?}");
            assert!(model.setup.configuration_blocker_for("share:b").is_none());
            assert!(model.can_cancel_current_setup(), "{recovery:?}");
            assert_eq!(model.live_setup(), Some(&context), "{recovery:?}");
            assert!(!model.unfinished_work().has_setup(), "{recovery:?}");
            assert_eq!(model.setup_settlement(&context.id), None, "{recovery:?}");
            if recovery == Some(SetupRecovery::Continue) {
                assert_eq!(model.setup.resumable_pairing(), Some(&context));
                assert_eq!(model.setup.replaceable_pairing(), Some(&context));
            } else {
                assert_eq!(model.setup.resumable_pairing(), None);
                assert_eq!(model.setup.replaceable_pairing(), None);
            }
        }
        let replace = Setup::Failed {
            context: context.clone(),
            recovery: Some(SetupRecovery::Replace),
            suggest_access_key: false,
            error: Failure::new("setup_replace", "unfinished pairing"),
        };
        assert_eq!(replace.resumable_pairing(), None);
        assert_eq!(replace.replaceable_pairing(), Some(&context));
    }
}

#[test]
fn unknown_and_missing_recovery_settle_without_offering_cancellation() {
    for owner in ["share:a", ""] {
        let context = pairing(owner);
        let error = Failure::new("setup_failed", "storage unavailable");
        for recovery in [Some(SetupRecovery::Unknown), None] {
            let model = Model {
                setup: Setup::Failed {
                    context: context.clone(),
                    recovery,
                    suggest_access_key: false,
                    error: error.clone(),
                },
                ..Model::default()
            };

            assert!(!model.setup.is_paused_pairing(), "{recovery:?}");
            assert!(!model.setup.has_active_work(), "{recovery:?}");
            assert!(model.setup.is_settled(), "{recovery:?}");
            assert!(model.setup.can_configure(), "{recovery:?}");
            assert!(model.setup.configuration_blocker_for("share:b").is_none());
            assert!(!model.can_cancel_current_setup(), "{recovery:?}");
            assert_eq!(model.live_setup(), None, "{recovery:?}");
            assert!(!model.unfinished_work().has_setup(), "{recovery:?}");
            assert_eq!(
                model.setup_settlement(&context.id),
                Some(crate::SetupSettlement::Failed(&error)),
                "{recovery:?}"
            );
            assert!(model.setup.resumable_pairing().is_none(), "{recovery:?}");
        }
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
            assert!(setup.has_active_work());
            assert!(!setup.is_paused_pairing());
            assert!(!setup.is_settled());
            assert!(!setup.can_configure());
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

#[test]
fn live_setup_drops_ended_share_paused_pairings_but_keeps_active_cleanup() {
    let ended_share = Operation {
        id: "share:a".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(Share {
            operation_id: "share:a".into(),
            created_at_ms: 0,
            selection: None,
            omissions: None,
            state: ShareState::Finished {
                result: Completion {
                    outcome: Outcome::Stopped,
                    stop_reason: StopReason::ShareStopped,
                    error: String::new(),
                    cleanup_error: String::new(),
                },
                error: None,
                authorization: None,
            },
        })),
    };
    let share_ctx = pairing("share:a");
    for recovery in [Some(SetupRecovery::Continue), Some(SetupRecovery::Cancel)] {
        let model = Model {
            operations: vec![ended_share.clone()],
            setup: Setup::Failed {
                context: share_ctx.clone(),
                recovery,
                suggest_access_key: false,
                error: Failure::new("setup_failed", "offline"),
            },
            ..Model::default()
        };
        assert_eq!(model.live_setup(), None, "{recovery:?}");
    }

    // Active cancellation / failure on an ended share still locks Settings and stays visible.
    for active in [
        Setup::Cancelling {
            context: share_ctx.clone(),
        },
        Setup::CancelFailed {
            context: share_ctx.clone(),
            error: Failure::new("setup_cancel_failed", "offline"),
        },
        Setup::Failed {
            context: share_ctx.clone(),
            recovery: Some(SetupRecovery::RetryCancel),
            suggest_access_key: false,
            error: Failure::new("setup_cancel_failed", "offline"),
        },
    ] {
        let model = Model {
            operations: vec![ended_share.clone()],
            setup: active,
            ..Model::default()
        };
        assert_eq!(model.live_setup(), Some(&share_ctx));
    }

    // Global paused setups are never tied to an ended share.
    let global_ctx = pairing("");
    let global_paused = Model {
        operations: vec![ended_share],
        setup: Setup::Failed {
            context: global_ctx.clone(),
            recovery: Some(SetupRecovery::Continue),
            suggest_access_key: false,
            error: Failure::new("setup_failed", "offline"),
        },
        ..Model::default()
    };
    assert_eq!(global_paused.live_setup(), Some(&global_ctx));
}

#[test]
fn live_setup_drops_sharing_share_paused_pairings_but_keeps_preparing_active_and_other_scopes() {
    let share_with_state = |id: &str, state| Operation {
        id: id.into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(Share {
            operation_id: id.into(),
            created_at_ms: 0,
            selection: None,
            omissions: None,
            state,
        })),
    };
    let sharing_share = share_with_state(
        "share:a",
        ShareState::Sharing {
            task_id: "task:1".into(),
            url: "https://front.example/s/1#key".into(),
            backup_url: None,
            relay: None,
        },
    );
    let preparing_share = share_with_state(
        "share:a",
        ShareState::Preparing {
            task_id: "task:1".into(),
            error: None,
        },
    );
    let share_ctx = pairing("share:a");

    for recovery in [Some(SetupRecovery::Continue), Some(SetupRecovery::Cancel)] {
        let paused = Setup::Failed {
            context: share_ctx.clone(),
            recovery,
            suggest_access_key: false,
            error: Failure::new("setup_failed", "offline"),
        };
        // Preparing can still fall back to pre-link recovery, so keep it live.
        let preparing_model = Model {
            operations: vec![preparing_share.clone()],
            setup: paused.clone(),
            ..Model::default()
        };
        assert_eq!(
            preparing_model.live_setup(),
            Some(&share_ctx),
            "{recovery:?}"
        );

        // Once the share reaches Sharing, drop its paused setup projection.
        let sharing_model = Model {
            operations: vec![sharing_share.clone()],
            setup: paused,
            ..Model::default()
        };
        assert_eq!(sharing_model.live_setup(), None, "{recovery:?}");
    }

    // Active work remains visible even if the share has reached Sharing.
    for active in [
        Setup::Running {
            context: share_ctx.clone(),
            step: SetupStep::Discovering,
        },
        Setup::Cancelling {
            context: share_ctx.clone(),
        },
        Setup::CancelFailed {
            context: share_ctx.clone(),
            error: Failure::new("setup_cancel_failed", "offline"),
        },
        Setup::Failed {
            context: share_ctx.clone(),
            recovery: Some(SetupRecovery::RetryCancel),
            suggest_access_key: false,
            error: Failure::new("setup_cancel_failed", "offline"),
        },
    ] {
        let model = Model {
            operations: vec![sharing_share.clone()],
            setup: active,
            ..Model::default()
        };
        assert_eq!(model.live_setup(), Some(&share_ctx));
    }

    // Global setups and other shares' paused pairings remain live when share:a is Sharing.
    for owner in ["", "share:b"] {
        let ctx = pairing(owner);
        let model = Model {
            operations: vec![
                sharing_share.clone(),
                share_with_state(
                    "share:b",
                    ShareState::Preparing {
                        task_id: "task:2".into(),
                        error: None,
                    },
                ),
            ],
            setup: Setup::Failed {
                context: ctx.clone(),
                recovery: Some(SetupRecovery::Continue),
                suggest_access_key: false,
                error: Failure::new("setup_failed", "offline"),
            },
            ..Model::default()
        };
        assert_eq!(model.live_setup(), Some(&ctx), "owner={owner}");
    }
}
