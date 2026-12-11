use super::*;
use std::{ffi::OsString, path::PathBuf};

fn root(name: &str) -> PathBuf {
    std::env::current_dir().unwrap().join(name)
}

#[test]
fn deliberate_actions_have_distinct_ids_and_retries_preserve_native_paths() {
    let selection = ShareIntent::new(EntrySource::FileManager, vec![root("资料"), root("folder")]);
    let retry: ShareIntent = protocol::decode(&protocol::encode(&selection).unwrap()).unwrap();
    assert_eq!(selection, retry);
    assert_ne!(
        selection.id,
        ShareIntent::new(EntrySource::FileManager, selection.roots.clone()).id
    );
    let preserved = ShareIntent::with_id(selection.id, EntrySource::ShareTarget, selection.roots);
    assert_eq!(preserved.id, selection.id);
    assert_eq!(preserved.source, EntrySource::ShareTarget);
}

#[cfg(windows)]
#[test]
fn ipc_preserves_unpaired_utf16_for_explicit_host_rejection() {
    use std::os::windows::ffi::OsStringExt;
    let path = root("native").join(OsString::from_wide(&[0xd800]));
    let intent = ShareIntent::new(EntrySource::FileManager, vec![path]);
    assert_eq!(
        protocol::decode::<ShareIntent>(&protocol::encode(&intent).unwrap()).unwrap(),
        intent
    );
}

#[cfg(unix)]
#[test]
fn ipc_preserves_non_utf8_unix_paths_for_explicit_host_rejection() {
    use std::os::unix::ffi::OsStringExt;
    let path = root("native").join(OsString::from_vec(vec![b'f', 0xff, b'o']));
    let intent = ShareIntent::new(EntrySource::FileManager, vec![path]);
    assert_eq!(
        protocol::decode::<ShareIntent>(&protocol::encode(&intent).unwrap()).unwrap(),
        intent
    );
}

#[test]
fn command_line_resolves_in_the_invoking_directory_without_scanning() {
    let cwd = root("invoker");
    let args = ["--compact", "--live-share", "资料.txt", "missing/folder"].map(OsString::from);
    assert_eq!(launch::classify(&args), launch::LaunchKind::Interactive);
    let parsed = launch::parse(args, &cwd).unwrap();
    assert_eq!(parsed.kind(), launch::LaunchKind::Interactive);
    let launch::Launch::Application {
        activation: Activation::ShareSelection(intent),
        compact,
    } = parsed
    else {
        panic!("share launch");
    };
    assert!(compact);
    assert_eq!(intent.source, EntrySource::CommandLine);
    assert_eq!(
        intent.roots,
        vec![cwd.join("资料.txt"), cwd.join("missing/folder")]
    );
}

#[test]
fn file_manager_launch_preserves_mixed_roots_dash_names_and_interactive_kind() {
    let cwd = root("invoker");
    let args = ["--file-manager-share", "-weird.txt", "--host-check"].map(OsString::from);
    assert_eq!(launch::classify(&args), launch::LaunchKind::Interactive);
    let parsed = launch::parse(args, &cwd).unwrap();
    assert_eq!(parsed.kind(), launch::LaunchKind::Interactive);
    let launch::Launch::Application {
        activation: Activation::ShareSelection(intent),
        compact,
    } = parsed
    else {
        panic!("file manager launch");
    };
    assert!(!compact);
    assert_eq!(intent.source, EntrySource::FileManager);
    assert_eq!(
        intent.roots,
        vec![cwd.join("-weird.txt"), cwd.join("--host-check")]
    );
}

#[test]
fn activation_token_rejects_empty_control_and_oversized_values_including_wire_decode() {
    let valid = ActivationToken::parse("xdg-token-123").unwrap();
    assert_eq!(valid.as_str(), "xdg-token-123");
    assert_eq!(ActivationToken::parse(""), None);
    assert_eq!(ActivationToken::parse("bad\ntoken"), None);
    assert_eq!(ActivationToken::parse("bad\0token"), None);
    assert_eq!(
        ActivationToken::parse("a".repeat(protocol::MAX_ACTIVATION_TOKEN_BYTES + 1)),
        None
    );

    let envelope = DispatchEnvelope {
        activation: Activation::ShowWindow,
        activation_token: Some(valid.clone()),
    };
    assert_eq!(
        protocol::decode::<DispatchEnvelope>(&protocol::encode(&envelope).unwrap()).unwrap(),
        envelope
    );
    let malformed = br#"{"activation":{"kind":"show_window"},"activation_token":"bad\ntoken"}"#;
    assert!(protocol::decode::<DispatchEnvelope>(malformed).is_err());

    for foreground in [
        ForegroundPresentation::AlreadyHandled,
        ForegroundPresentation::Focus,
        ForegroundPresentation::WithToken(valid),
    ] {
        let request = Request::Activate {
            instance: IntentId::new(),
            activation: Activation::ShowWindow,
            foreground: foreground.clone(),
        };
        let decoded: Request = protocol::decode(&protocol::encode(&request).unwrap()).unwrap();
        assert!(matches!(
            decoded,
            Request::Activate { foreground: actual, .. } if actual == foreground
        ));
    }
    let malformed_request = br#"{"request":"activate","instance":"00000000-0000-0000-0000-000000000000","activation":{"kind":"show_window"},"foreground":{"mode":"with_token","token":"bad\ntoken"}}"#;
    assert!(protocol::decode::<Request>(malformed_request).is_err());
}

#[test]
fn invalid_and_oversized_selections_are_never_truncated() {
    assert!(
        ShareIntent::new(EntrySource::Drop, vec![])
            .validate()
            .is_err()
    );
    assert!(
        ShareIntent::new(EntrySource::Drop, vec![PathBuf::from("relative")])
            .validate()
            .is_err()
    );
    let mut intent = ShareIntent::new(
        EntrySource::FileManager,
        vec![root("file"); MAX_SELECTED_ROOTS],
    );
    assert!(intent.validate().is_ok());
    intent.roots.push(root("extra"));
    assert!(intent.validate().is_err());
    assert!(protocol::decode::<Activation>(&vec![0; protocol::MAX_MESSAGE_BYTES + 1]).is_err());
}

#[test]
fn empty_startup_selection_and_conflicting_modes_preserve_launch_kind() {
    let cwd = root("invoker");
    for (args, expected_kind) in [
        (vec!["--live-share"], launch::LaunchKind::Interactive),
        (
            vec!["--file-manager-share"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--compact", "--file-manager-share"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--compact", "--dispatch", "not-a-uuid"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--dispatch", "--host-check"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--preview", "--live-share", "file"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--preview", "--file-manager-share", "file"],
            launch::LaunchKind::Interactive,
        ),
        (
            vec!["--share-delay-ms=invalid", "--host-check"],
            launch::LaunchKind::Interactive,
        ),
        (vec!["--unknown"], launch::LaunchKind::Interactive),
        (vec!["--host-check", "file"], launch::LaunchKind::Diagnostic),
        (
            vec!["--compact", "--identity-check", "extra"],
            launch::LaunchKind::Diagnostic,
        ),
    ] {
        let os_args: Vec<OsString> = args.into_iter().map(OsString::from).collect();
        assert_eq!(launch::classify(&os_args), expected_kind);
        let error = launch::parse(os_args, &cwd).err().expect("parse error");
        assert_eq!(error.kind, expected_kind);
    }

    for diagnostic_args in [
        vec!["--host-check"],
        vec!["--identity-check"],
        vec!["--compact", "--host-check"],
    ] {
        let os_args: Vec<OsString> = diagnostic_args.into_iter().map(OsString::from).collect();
        assert_eq!(launch::classify(&os_args), launch::LaunchKind::Diagnostic);
        let parsed = launch::parse(os_args, &cwd).unwrap();
        assert_eq!(parsed.kind(), launch::LaunchKind::Diagnostic);
    }

    let literal_flag_file = ["--live-share", "--host-check"].map(OsString::from);
    assert_eq!(
        launch::classify(&literal_flag_file),
        launch::LaunchKind::Interactive
    );
    assert_eq!(
        launch::parse(literal_flag_file, &cwd).unwrap().kind(),
        launch::LaunchKind::Interactive
    );
}

#[test]
fn dispatch_endpoint_matches_valid_dispatch_invocations_only() {
    let valid_id = uuid::Uuid::new_v4().to_string();
    let direct = [OsString::from("--dispatch"), OsString::from(&valid_id)];
    assert_eq!(
        launch::dispatch_endpoint(&direct).as_deref(),
        Some(valid_id.as_str())
    );

    let prefixed = [
        OsString::from("--compact"),
        OsString::from("--dispatch"),
        OsString::from(&valid_id),
    ];
    assert_eq!(
        launch::dispatch_endpoint(&prefixed).as_deref(),
        Some(valid_id.as_str())
    );

    for non_dispatch in [
        vec![],
        vec!["--dispatch"],
        vec!["--dispatch", "not-a-uuid"],
        vec!["--dispatch", valid_id.as_str(), "extra"],
        vec!["--live-share", "--dispatch"],
    ] {
        let args: Vec<OsString> = non_dispatch.into_iter().map(OsString::from).collect();
        assert_eq!(launch::dispatch_endpoint(&args), None);
    }
}
