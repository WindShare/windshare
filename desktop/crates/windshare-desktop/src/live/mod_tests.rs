use super::{
    RunError, StartupOwnership,
    application::{ActivationError, Application, ForegroundRequest, ShareOwner, SubmissionError},
    format_macos_service_selection_error, handle_macos_open_urls_result,
    handle_macos_service_selection,
    presentation::{DeferredPresentation, FallbackPresentation, resolve_presentation},
    run_or_deliver, run_with_ownership,
};
use crate::localization::{ActiveLanguage, Language};
use std::path::PathBuf;
use windshare_activation::{
    Activation, ActivationToken, EntrySource, ShareIntent, macos::SelectionUrlError,
};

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
fn deliver_only_ownership_forwards_without_claiming_lock_or_running_owner() {
    let activation = sample_share();
    let mut elected = false;
    let mut owner_started = false;
    let mut forwarded = None;

    let result = run_with_ownership(
        StartupOwnership::DeliverOnly,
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

    let mut in_place_owner_started = false;
    let in_place = run_with_ownership(
        StartupOwnership::ElectInPlace,
        "scope-in-place",
        sample_share(),
        None,
        |_| Ok::<Option<()>, &str>(Some(())),
        |_, _, _| -> Result<(), &str> { panic!("in-place election must not forward") },
        |_, (), _, _| {
            in_place_owner_started = true;
            Ok(())
        },
    );
    assert!(in_place_owner_started);
    assert_eq!(in_place, Ok(()));
}

#[test]
fn failed_bundle_handoff_belongs_to_the_invoking_cli() {
    let result = run_with_ownership(
        StartupOwnership::DeliverOnly,
        (),
        Activation::ShowWindow,
        None,
        |()| -> Result<Option<()>, &str> { panic!("unexpected election") },
        |(), _, _| Err("app exited"),
        |(), (), _, _| panic!("unexpected owner"),
    );
    assert_eq!(result, Err(RunError::CliHandoff("app exited".into())));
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

#[derive(Clone, Default)]
struct StubOwner;

impl ShareOwner for StubOwner {
    fn create(&self, intent: ShareIntent) -> Result<String, windshare_host::AdmissionError> {
        Ok(intent.id.to_string())
    }

    fn begin_shutdown(&self) {}
}

#[test]
fn macos_open_urls_queues_typed_errors_and_services_follow_active_language() {
    let app = Application::new();
    let active_en = ActiveLanguage::new(Language::English);
    let active_zh = ActiveLanguage::new(Language::SimplifiedChinese);

    assert_eq!(
        format_macos_service_selection_error(&active_en, SelectionUrlError::NonLocal),
        Language::English.selection_url_error(SelectionUrlError::NonLocal)
    );
    assert_eq!(
        format_macos_service_selection_error(&active_zh, SelectionUrlError::NonLocal),
        Language::SimplifiedChinese.selection_url_error(SelectionUrlError::NonLocal)
    );

    assert_eq!(
        handle_macos_service_selection(&app, &active_en, vec![PathBuf::from("/tmp/a.txt")]),
        Err(Language::English
            .submission_error(SubmissionError::Starting)
            .to_owned())
    );
    assert_eq!(
        handle_macos_service_selection(&app, &active_zh, vec![PathBuf::from("/tmp/a.txt")]),
        Err(Language::SimplifiedChinese
            .submission_error(SubmissionError::Starting)
            .to_owned())
    );

    app.start(StubOwner);
    handle_macos_open_urls_result(&app, Err(SelectionUrlError::Malformed), 1);
    let pending = app.drain_pending();
    assert_eq!(
        pending.error,
        Some(ActivationError::SelectionUrl(SelectionUrlError::Malformed))
    );
    assert_eq!(pending.foreground, Some(ForegroundRequest::Focus));

    app.begin_shutdown();
    assert_eq!(
        handle_macos_service_selection(&app, &active_zh, vec![PathBuf::from("/tmp/a.txt")]),
        Err(Language::SimplifiedChinese
            .submission_error(SubmissionError::ApplicationClosing)
            .to_owned())
    );
}
