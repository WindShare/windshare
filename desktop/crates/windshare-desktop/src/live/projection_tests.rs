use super::update_share;
use crate::model::{Share, ShareAge, ShareContents, ShareError, ShareSource, ShareState};
use windshare_host::{
    Completion, Failure, Operation, OperationState, Outcome, SelectedRoot, Selection,
    Share as HostShare, ShareAuthorization, ShareState as HostState, StopReason,
};
use windshare_ui::{Icon, Tone};

fn failed_anonymous_operation() -> Operation {
    Operation {
        id: "op-1".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(HostShare {
            operation_id: "op-1".into(),
            created_at_ms: 1_000,
            selection: None,
            omissions: None,
            state: HostState::Finished {
                result: Completion {
                    outcome: Outcome::Failed,
                    stop_reason: StopReason::None,
                    error: "anonymous disallowed".into(),
                    cleanup_error: String::new(),
                },
                error: Some(Failure {
                    code: "startup_failed".into(),
                    message: "anonymous disallowed".into(),
                    engine_code: Some("relay_anonymous_disallowed".into()),
                    connection_problem: None,
                    destination_binding: None,
                    retry_after_ms: None,
                    source_path: None,
                    source_invalid_name: None,
                    selection_collision: None,
                    config_failure: None,
                }),
                authorization: Some(ShareAuthorization::Official),
            },
        })),
    }
}

fn empty_share() -> Share {
    Share {
        id: 1,
        source: ShareSource::Native {
            operation_id: "op-1".into(),
        },
        name: "notes.txt".into(),
        contents: ShareContents::Selected(1),
        size: None,
        age: ShareAge::JUST_NOW,
        tone: Tone::Mint,
        symbol: Icon::File,
        omissions: None,
        state: ShareState::Preparing {
            error: None,
            wait: None,
        },
    }
}

#[test]
fn update_share_freezes_anonymous_disallowed_account_presence_across_later_account_changes() {
    let operation = failed_anonymous_operation();

    let mut guest_share = empty_share();
    update_share(&mut guest_share, &operation, false, false);
    assert_eq!(
        guest_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: false })
    );
    // Signing in later must not rewrite the historical failure into a verification error.
    update_share(&mut guest_share, &operation, true, false);
    assert_eq!(
        guest_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: false })
    );

    let mut signed_in_share = empty_share();
    update_share(&mut signed_in_share, &operation, true, false);
    assert_eq!(
        signed_in_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: true })
    );
    // Signing out later must not rewrite the historical verification failure.
    update_share(&mut signed_in_share, &operation, false, false);
    assert_eq!(
        signed_in_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: true })
    );
}

#[test]
fn update_share_preserves_stop_vs_cancel_intent_through_background_stopping() {
    let live_operation = Operation {
        id: "op-1".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(HostShare {
            operation_id: "op-1".into(),
            created_at_ms: 1_000,
            selection: None,
            omissions: None,
            state: HostState::Sharing {
                task_id: "engine:1".into(),
                url: "https://windshare.top/s/abc#key".into(),
                backup_url: None,
                pickup: None,
                idle: None,
                relay: None,
            },
        })),
    };
    let stopping_operation = Operation {
        id: "op-1".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(HostShare {
            operation_id: "op-1".into(),
            created_at_ms: 1_000,
            selection: None,
            omissions: None,
            state: HostState::Stopping {
                task_id: Some("engine:1".into()),
            },
        })),
    };

    let mut live_share = empty_share();
    update_share(&mut live_share, &live_operation, false, false);
    assert!(live_share.live());
    // Local stop fence hides live link immediately even before host snapshot updates.
    update_share(&mut live_share, &live_operation, false, true);
    assert!(matches!(
        live_share.state,
        ShareState::Stopping { cancelled: false }
    ));
    // Subsequent host Stopping snapshot preserves stopped (non-cancelled) intent.
    update_share(&mut live_share, &stopping_operation, false, false);
    assert!(matches!(
        live_share.state,
        ShareState::Stopping { cancelled: false }
    ));

    let mut preparing_share = empty_share();
    update_share(&mut preparing_share, &stopping_operation, false, false);
    assert!(matches!(
        preparing_share.state,
        ShareState::Stopping { cancelled: true }
    ));
}

#[test]
fn update_share_formats_file_size_with_shared_byte_formatter() {
    let operation = Operation {
        id: "op-1".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(HostShare {
            operation_id: "op-1".into(),
            created_at_ms: 1_000,
            selection: Some(Selection {
                count: 1,
                root: Some(SelectedRoot::File {
                    name: "archive.bin".into(),
                    file_size: 1_048_575,
                }),
            }),
            omissions: None,
            state: HostState::Sharing {
                task_id: "engine:1".into(),
                url: "https://windshare.top/s/abc#key".into(),
                backup_url: None,
                pickup: None,
                idle: None,
                relay: None,
            },
        })),
    };

    let mut share = empty_share();
    update_share(&mut share, &operation, false, false);
    assert_eq!(share.size.as_deref(), Some("1.0 MB"));
}
