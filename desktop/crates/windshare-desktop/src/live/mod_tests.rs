use super::{
    RunError,
    application::ForegroundRequest,
    presentation::{DeferredPresentation, FallbackPresentation, resolve_presentation},
    run_or_forward,
};
use std::path::PathBuf;
use windshare_activation::{Activation, ActivationToken, EntrySource, ShareIntent};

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

    let result = run_or_forward(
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

    let result = run_or_forward(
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
    let elect_error = run_or_forward(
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

    let forward_error = run_or_forward(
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
