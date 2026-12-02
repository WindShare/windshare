use super::update_share;
use crate::model::{Share, ShareAge, ShareContents, ShareError, ShareSource, ShareState};
use windshare_host::{
    Completion, Failure, Operation, OperationState, Outcome, Share as HostShare,
    ShareAuthorization, ShareState as HostState, StopReason,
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
                    source_path: None,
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
        age: ShareAge::JustNow,
        tone: Tone::Mint,
        symbol: Icon::File,
        omissions: None,
        state: ShareState::Preparing { error: None },
    }
}

#[test]
fn update_share_freezes_anonymous_disallowed_account_presence_across_later_account_changes() {
    let operation = failed_anonymous_operation();

    let mut guest_share = empty_share();
    update_share(&mut guest_share, &operation, false);
    assert_eq!(
        guest_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: false })
    );
    // Signing in later must not rewrite the historical failure into a verification error.
    update_share(&mut guest_share, &operation, true);
    assert_eq!(
        guest_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: false })
    );

    let mut signed_in_share = empty_share();
    update_share(&mut signed_in_share, &operation, true);
    assert_eq!(
        signed_in_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: true })
    );
    // Signing out later must not rewrite the historical verification failure.
    update_share(&mut signed_in_share, &operation, false);
    assert_eq!(
        signed_in_share.error(),
        Some(&ShareError::RelayAnonymousDisallowed { has_account: true })
    );
}
