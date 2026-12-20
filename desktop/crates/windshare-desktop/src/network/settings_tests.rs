use super::super::{InlineSetupBanner, NetworkSettingsState, settings_setup_banner};
use crate::localization::Text;
use windshare_host::{
    Failure, Model, RelayOperation, Setup, SetupContext, SetupRecovery, SetupRequest,
    SetupRequestKind,
};

fn relay_context(id: &str, relay_url: &str) -> SetupContext {
    SetupContext {
        id: id.into(),
        operation_id: String::new(),
        frontend_saved: false,
        relay_url: relay_url.into(),
        relay_operation: Some(RelayOperation::AddProfile),
        relay_saved: false,
        relay_removed: false,
        isolated_records: 0,
    }
}

fn revocation_model(id: &str, relay_url: &str) -> Model {
    Model {
        setup: Setup::Failed {
            context: relay_context(id, relay_url),
            recovery: Some(SetupRecovery::Revoke),
            suggest_access_key: false,
            error: Failure::new(
                Failure::CODE_SETUP_REVOCATION_PENDING,
                "credential revocation still pending",
            ),
        },
        ..Model::default()
    }
}

#[test]
fn settings_cancel_entering_revoke_keeps_transient_retry_without_activating_live_setup() {
    let relay_url = "https://relay.example";
    let mut state = NetworkSettingsState::default();
    let paused = Model {
        setup: Setup::Failed {
            context: relay_context("setup:1", relay_url),
            recovery: Some(SetupRecovery::Continue),
            suggest_access_key: false,
            error: Failure::new("setup_unreachable", "console unreachable"),
        },
        ..Model::default()
    };
    assert_eq!(state.observe_active_setup(&paused), Some("setup:1"));
    assert_eq!(
        state.inline_setup_banner(&paused),
        Some(InlineSetupBanner {
            relay_url: Some(relay_url),
            can_resume: true,
        })
    );

    // Cancel settles locally while remote revocation fails -> transient retry card.
    let revoke = revocation_model("setup:1", relay_url);
    assert_eq!(revoke.live_setup(), None);
    assert_eq!(settings_setup_banner(&revoke), None);
    assert!(revoke.setup.can_configure());
    assert!(!revoke.has_unfinished_work());
    assert!(revoke.can_cancel_current_setup());
    assert!(state.revocation_retry_visible(&revoke));
    assert_eq!(
        state.inline_setup_banner(&revoke),
        Some(InlineSetupBanner {
            relay_url: Some(relay_url),
            can_resume: false,
        })
    );
    // `inline_feedback` still exposes the error so command_feedback deduplication keeps working.
    assert!(matches!(
        state.inline_feedback(&revoke),
        Some(Err(ref error)) if error.code == Failure::CODE_SETUP_REVOCATION_PENDING
    ));

    // Clicking "Retry revocation" queues a local Cancel request before `Setup::Cancelling`
    // arrives; keep the banner mounted while disabling the retry button to prevent flicker.
    let mut retrying_local = revoke;
    retrying_local.setup_request = SetupRequest::Pending {
        id: "setup:1".into(),
        operation_id: String::new(),
        kind: SetupRequestKind::Cancel {
            acknowledged: false,
        },
    };
    assert!(!retrying_local.can_cancel_current_setup());
    assert!(state.revocation_retry_visible(&retrying_local));
    assert_eq!(
        state.inline_setup_banner(&retrying_local),
        Some(InlineSetupBanner {
            relay_url: Some(relay_url),
            can_resume: false,
        })
    );

    // Host acknowledges cancellation and then settles to Cancelled.
    let cancelling = Model {
        setup: Setup::Cancelling {
            context: relay_context("setup:1", relay_url),
        },
        setup_request: SetupRequest::Pending {
            id: "setup:1".into(),
            operation_id: String::new(),
            kind: SetupRequestKind::Cancel { acknowledged: true },
        },
        ..Model::default()
    };
    assert!(!state.revocation_retry_visible(&cancelling));
    assert_eq!(
        state.inline_setup_banner(&cancelling),
        Some(InlineSetupBanner {
            relay_url: None,
            can_resume: false,
        })
    );

    let cancelled = Model {
        setup: Setup::Cancelled {
            context: relay_context("setup:1", relay_url),
        },
        ..Model::default()
    };
    assert!(!state.revocation_retry_visible(&cancelled));
    assert_eq!(state.inline_setup_banner(&cancelled), None);
    assert!(matches!(
        state.inline_feedback(&cancelled),
        Some(Ok(Text::SetupCancelled))
    ));
}

#[test]
fn revocation_retry_banner_respects_empty_url_preemption_and_transient_clearing() {
    let mut state = NetworkSettingsState {
        inline_request_id: Some("setup:1".into()),
        ..NetworkSettingsState::default()
    };

    // An empty relay URL omits the header line instead of rendering a blank label.
    let empty_url = revocation_model("setup:1", "");
    assert!(state.revocation_retry_visible(&empty_url));
    assert_eq!(
        state.inline_setup_banner(&empty_url),
        Some(InlineSetupBanner {
            relay_url: None,
            can_resume: false,
        })
    );

    // A pending request for a different setup hides the transient retry banner.
    let mut preempted = revocation_model("setup:1", "https://relay.example");
    preempted.setup_request = SetupRequest::Pending {
        id: "setup:2".into(),
        operation_id: "share:1".into(),
        kind: SetupRequestKind::Configure,
    };
    assert!(!state.revocation_retry_visible(&preempted));
    assert_eq!(state.inline_setup_banner(&preempted), None);

    // Non-Revoke settled failures never render the revocation retry banner.
    for recovery in [
        Some(SetupRecovery::Restart),
        Some(SetupRecovery::Blocked),
        Some(SetupRecovery::Replace),
        None,
    ] {
        let non_revoke = Model {
            setup: Setup::Failed {
                context: relay_context("setup:1", "https://relay.example"),
                recovery,
                suggest_access_key: false,
                error: Failure::new("setup_failed", "failed"),
            },
            ..Model::default()
        };
        assert!(!state.revocation_retry_visible(&non_revoke), "{recovery:?}");
        assert_eq!(state.inline_setup_banner(&non_revoke), None, "{recovery:?}");
    }

    // Navigating away or opening a modal clears transient state and does not resurrect Revoke.
    let revoke = revocation_model("setup:1", "https://relay.example");
    state.clear_transient();
    assert!(!state.revocation_retry_visible(&revoke));
    assert_eq!(state.inline_setup_banner(&revoke), None);
    assert_eq!(state.observe_active_setup(&revoke), None);
    assert!(!state.revocation_retry_visible(&revoke));

    // Overwriting `inline_request_id` with another Settings action also clears the retry banner.
    state.inline_request_id = Some("setup:2".into());
    assert!(!state.revocation_retry_visible(&revoke));
    assert_eq!(state.inline_setup_banner(&revoke), None);
}
