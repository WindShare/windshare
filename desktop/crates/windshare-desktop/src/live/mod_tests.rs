use super::{
    RunError,
    application::{
        ActivationError, Application, ForegroundRequest, PendingPresentations, ShareOwner,
        SubmissionError,
    },
    handle_macos_open_urls_result, handle_macos_service_selection,
    presentation::{DeferredPresentation, FallbackPresentation, resolve_presentation},
    run_or_deliver,
};
use crate::localization::{ActiveLanguage, Language};
use std::path::PathBuf;
use windshare_activation::{
    Activation, ActivationToken, EntrySource, ShareIntent,
    launch::LaunchOrigin,
    macos::{SelectionUrlError, bundle::CliLauncher},
};
use windshare_host::AdmissionError;

fn sample_share() -> Activation {
    Activation::ShareSelection(ShareIntent::new(
        EntrySource::FileManager,
        vec![PathBuf::from("/tmp/windshare-test-file")],
    ))
}

#[test]
fn cold_start_claims_owner_in_place_without_forwarding_and_propagates_launch_error() {
    let activation = sample_share();
    let token = ActivationToken::parse("tok-cold-in-place").unwrap();
    let mut forwarded = false;
    let mut captured = None;

    let result = run_or_deliver(
        LaunchOrigin::Desktop,
        "scope-a",
        activation.clone(),
        Some(token.clone()),
        |scope| -> Result<Option<&str>, &str> {
            assert_eq!(*scope, "scope-a");
            Ok(Some("owner-lock"))
        },
        |_, _, _| -> Result<(), &str> {
            forwarded = true;
            Ok(())
        },
        |scope, owner, received_activation, received_token| {
            captured = Some((scope, owner, received_activation, received_token));
            Err(RunError::Launch("listener bind failed".into()))
        },
    );

    assert!(
        !forwarded,
        "cold start must not forward or spawn a second owner"
    );
    assert_eq!(
        captured,
        Some(("scope-a", "owner-lock", activation, Some(token)))
    );
    assert_eq!(result, Err(RunError::Launch("listener bind failed".into())));
}

#[test]
fn warm_start_forwards_activation_and_token_without_running_owner() {
    let activation = sample_share();
    let token = ActivationToken::parse("tok-warm-handoff").unwrap();
    let mut owner_started = false;
    let mut forwarded = None;

    let result = run_or_deliver(
        LaunchOrigin::Desktop,
        "scope-b",
        activation.clone(),
        Some(token.clone()),
        |_| Ok::<Option<()>, &str>(None),
        |scope, received_activation, received_token| -> Result<(), &str> {
            forwarded = Some((*scope, received_activation.clone(), received_token));
            Ok(())
        },
        |_, (), _, _| {
            owner_started = true;
            Ok(())
        },
    );

    assert!(!owner_started);
    assert_eq!(result, Ok(()));
    assert_eq!(forwarded, Some(("scope-b", activation, Some(token))));
}

#[test]
fn election_and_forwarding_errors_surface_as_launch_errors() {
    let mut forwarded = false;
    let mut owner_started = false;
    let elect_error = run_or_deliver(
        LaunchOrigin::Desktop,
        "scope-err",
        Activation::ShowWindow,
        None,
        |_| -> Result<Option<()>, &str> { Err("mutex open denied") },
        |_, _, _| -> Result<(), &str> {
            forwarded = true;
            Ok(())
        },
        |_, (), _, _| {
            owner_started = true;
            Ok(())
        },
    );
    assert!(!forwarded);
    assert!(!owner_started);
    assert_eq!(
        elect_error,
        Err(RunError::Launch("mutex open denied".into()))
    );

    let forward_error = run_or_deliver(
        LaunchOrigin::Desktop,
        "scope-warm-err",
        Activation::ShowWindow,
        None,
        |_| Ok::<Option<()>, &str>(None),
        |_, _, _| -> Result<(), &str> { Err("owner timed out") },
        |_, (), _, _| panic!("owner must not run when election fails"),
    );
    assert_eq!(
        forward_error,
        Err(RunError::Launch("owner timed out".into()))
    );
}

#[test]
fn installed_cli_forwards_without_claiming_lock_or_running_owner() {
    let activation = sample_share();
    let mut elected = false;
    let mut owner_started = false;
    let mut forwarded = None;

    let result = run_or_deliver(
        LaunchOrigin::InstalledCli(CliLauncher::Wrapper),
        "scope-bundle-handoff",
        activation.clone(),
        None,
        |_| -> Result<Option<()>, &str> {
            elected = true;
            Ok(Some(()))
        },
        |scope, received_activation, received_token| -> Result<(), &str> {
            forwarded = Some((*scope, received_activation.clone(), received_token));
            Ok(())
        },
        |_, (), _, _| {
            owner_started = true;
            Ok(())
        },
    );

    assert!(
        !elected,
        "deliver-only handoff must not claim in-place lock"
    );
    assert!(!owner_started);
    assert_eq!(result, Ok(()));
    assert_eq!(forwarded, Some(("scope-bundle-handoff", activation, None)));
}

#[test]
fn failed_bundle_handoff_surfaces_as_a_launch_error() {
    let result = run_or_deliver(
        LaunchOrigin::InstalledCli(CliLauncher::ExternalSymlink),
        (),
        Activation::ShowWindow,
        None,
        |()| -> Result<Option<()>, &str> { panic!("unexpected election") },
        |(), _, _| Err("app exited"),
        |(), (), _, _| panic!("unexpected owner"),
    );
    assert_eq!(result, Err(RunError::Launch("app exited".into())));
}

#[test]
fn presentation_resolution_prefers_external_requests_and_falls_back_when_absent() {
    let token = ActivationToken::parse("tok-resolve").expect("valid token");

    assert_eq!(resolve_presentation(None, None), None);
    assert_eq!(
        resolve_presentation(None, Some(FallbackPresentation::ColdStart)),
        Some(DeferredPresentation::ColdStart)
    );
    assert_eq!(
        resolve_presentation(None, Some(FallbackPresentation::InAppRecovery)),
        Some(DeferredPresentation::InAppRecovery)
    );

    for fallback in [
        None,
        Some(FallbackPresentation::ColdStart),
        Some(FallbackPresentation::InAppRecovery),
    ] {
        assert_eq!(
            resolve_presentation(Some(ForegroundRequest::Focus), fallback),
            Some(DeferredPresentation::External(None))
        );
        assert_eq!(
            resolve_presentation(Some(ForegroundRequest::WithToken(token.clone())), fallback),
            Some(DeferredPresentation::External(Some(token.clone())))
        );
    }
}

#[derive(Clone)]
struct StubOwner(Result<(), AdmissionError>);

impl ShareOwner for StubOwner {
    fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError> {
        assert_eq!(intent.source, EntrySource::FileManager);
        self.0.map(|()| intent.id.to_string())
    }

    fn begin_shutdown(&self) {}
}

fn selection() -> Vec<PathBuf> {
    vec![std::env::temp_dir().join("a.txt")]
}

#[test]
fn macos_service_returns_localized_errors_and_queues_the_same_rejections_as_open_urls() {
    let app = Application::new();
    app.attach_owner(StubOwner(Err(AdmissionError::ShareLimitReached)));
    app.window_opened();
    let submission = SubmissionError::Admission(AdmissionError::ShareLimitReached);
    let invalid = SelectionUrlError::Unresolvable;

    for language in [Language::English, Language::SimplifiedChinese] {
        let active = ActiveLanguage::new(language);
        for (parsed, error, message) in [
            (
                Err(invalid),
                ActivationError::SelectionUrl(invalid),
                language.selection_url_error(invalid),
            ),
            (
                Ok(selection()),
                ActivationError::Submission(submission),
                language.submission_error(submission),
            ),
        ] {
            let expected = PendingPresentations {
                shares: Vec::new(),
                error: Some(error),
                foreground: Some(ForegroundRequest::Focus),
            };
            assert_eq!(
                handle_macos_service_selection(&app, &active, parsed.clone()),
                Err(message.to_owned())
            );
            assert_eq!(app.drain_pending(), expected);
            handle_macos_open_urls_result(&app, parsed, 1);
            assert_eq!(app.drain_pending(), expected);
        }
    }
    assert_eq!(app.generation(), 0);
}

#[test]
fn macos_service_retry_supersedes_a_pending_rejection_without_replaying_the_share() {
    let app = Application::new();
    app.attach_owner(StubOwner(Ok(())));
    let active = ActiveLanguage::new(Language::English);
    handle_macos_service_selection(&app, &active, Err(SelectionUrlError::TooManyItems))
        .unwrap_err();
    handle_macos_service_selection(&app, &active, Ok(selection())).unwrap();
    app.window_opened();

    let pending = app.drain_pending();
    assert_eq!(pending.shares.len(), 1);
    assert_eq!(pending.error, None);
    assert_eq!(pending.foreground, Some(ForegroundRequest::Focus));
    assert_eq!(app.generation(), 1);
    assert_eq!(app.drain_pending(), PendingPresentations::default());
}

#[test]
fn macos_service_reports_unavailable_owner_to_appkit_without_waking_the_window() {
    let app = Application::new();
    let active = ActiveLanguage::new(Language::SimplifiedChinese);
    let assert_unavailable = |error| {
        assert_eq!(
            handle_macos_service_selection(&app, &active, Ok(selection())),
            Err(active.get().submission_error(error).to_owned())
        );
        assert_eq!(app.drain_pending(), PendingPresentations::default());
    };
    assert_unavailable(SubmissionError::Starting);
    app.attach_owner(StubOwner(Ok(())));
    app.begin_shutdown();
    assert_unavailable(SubmissionError::ApplicationClosing);
}
