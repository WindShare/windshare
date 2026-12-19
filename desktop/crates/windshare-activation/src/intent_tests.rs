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

fn inspect_standard(args: impl IntoIterator<Item = OsString>) -> launch::StandardArgs {
    match launch::inspect(args) {
        launch::StartupMode::Standard(standard) => standard,
        launch::StartupMode::Dispatch { endpoint } => {
            panic!("expected standard launch, got dispatch {endpoint}")
        }
    }
}

#[test]
fn command_line_resolves_in_the_invoking_directory_without_scanning() {
    let cwd = root("invoker");
    let args = ["--compact", "--live-share", "资料.txt", "missing/folder"].map(OsString::from);
    let standard = inspect_standard(args);
    assert_eq!(standard.kind(), launch::LaunchKind::UserFacing);
    let parsed = standard.parse(&cwd).unwrap();
    assert_eq!(parsed.kind(), launch::LaunchKind::UserFacing);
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
fn file_manager_launch_preserves_mixed_roots_dash_names_and_user_facing_kind() {
    let cwd = root("invoker");
    let args = ["--file-manager-share", "-weird.txt", "--host-check"].map(OsString::from);
    let standard = inspect_standard(args);
    assert_eq!(standard.kind(), launch::LaunchKind::UserFacing);
    let parsed = standard.parse(&cwd).unwrap();
    assert_eq!(parsed.kind(), launch::LaunchKind::UserFacing);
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

#[cfg(target_os = "linux")]
#[test]
fn nautilus_preserves_item_boundaries_and_decodes_each_uri_once() {
    use std::os::unix::ffi::OsStrExt;

    let selection = concat!(
        "file:///tmp/report.txt\n",
        "file:///tmp/report.txt%0A\n",
        "file:///tmp/a%0Ab\n",
        "file:///tmp/dir%0a/child\n",
        "file://localhost/tmp/%E8%B5%84%E6%96%99%20+%23%250A\n",
        "file:///tmp/raw%FFbyte\n",
    );
    let standard = inspect_standard(["--nautilus-share", selection].map(OsString::from));
    let launch::Launch::Application {
        activation: Activation::ShareSelection(intent),
        ..
    } = standard.parse(&root("unrelated")).unwrap()
    else {
        panic!("expected a file manager selection");
    };
    assert_eq!(intent.source, EntrySource::FileManager);
    let paths: Vec<_> = intent
        .roots
        .iter()
        .map(|path| path.as_os_str().as_bytes())
        .collect();
    assert_eq!(
        paths,
        [
            b"/tmp/report.txt".as_slice(),
            b"/tmp/report.txt\n",
            b"/tmp/a\nb",
            b"/tmp/dir\n/child",
            "/tmp/资料 +#%0A".as_bytes(),
            b"/tmp/raw\xffbyte",
        ]
    );
}

#[cfg(target_os = "linux")]
#[test]
fn nautilus_rejects_the_entire_selection_if_any_item_is_ambiguous_or_remote() {
    for args in [
        vec!["--nautilus-share"],
        vec!["--nautilus-share", ""],
        vec!["--nautilus-share", "recent:///synthetic-recent-id\n"],
        vec!["--nautilus-share", "file:///tmp/a\nsftp://host/b\n"],
        vec!["--nautilus-share", "file:///tmp/a\nfile://other/tmp/b"],
        vec!["--nautilus-share", "file:///tmp/a\nfile:///tmp/%ZZ\n"],
        vec!["--nautilus-share", "file:///tmp/a\n\nfile:///tmp/b\n"],
        vec!["--nautilus-share", "file:///tmp/a\n\n"],
        vec!["--nautilus-share", "/tmp/a\n/tmp/b"],
        vec!["--nautilus-share", "file:///tmp/a", "b"],
    ] {
        let standard = inspect_standard(args.iter().map(OsString::from));
        let Err(error) = standard.parse(&root("unrelated")) else {
            panic!("unexpectedly accepted {args:?}");
        };
        assert_eq!(error.kind, launch::LaunchKind::UserFacing);
    }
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
            config: crate::ConfigRequirement::Unspecified,
            foreground: foreground.clone(),
            selection_feedback: protocol::SelectionFeedback::Window,
        };
        let decoded: Request = protocol::decode(&protocol::encode(&request).unwrap()).unwrap();
        assert!(matches!(
            decoded,
            Request::Activate { foreground: actual, .. } if actual == foreground
        ));
    }
    let malformed_request = br#"{"request":"activate","instance":"00000000-0000-0000-0000-000000000000","activation":{"kind":"show_window"},"foreground":{"mode":"with_token","token":"bad\ntoken"}}"#;
    assert!(protocol::decode::<Request>(malformed_request).is_err());

    for ack in [
        DispatchAck::Accepted,
        DispatchAck::rejected("cannot self-detach"),
    ] {
        assert_eq!(
            protocol::decode::<DispatchAck>(&protocol::encode(&ack).unwrap()).unwrap(),
            ack
        );
    }
    assert_eq!(
        DispatchAck::rejected("   "),
        DispatchAck::Rejected(DispatchAck::DEFAULT_REJECTION.into())
    );
    assert!(protocol::decode::<DispatchAck>(br#"{"status":"accepted","extra":1}"#).is_err());
    assert!(protocol::decode::<DispatchAck>(br#"{"status":"accepted","message":"x"}"#).is_err());
    assert!(protocol::decode::<DispatchAck>(br#"{"status":"rejected"}"#).is_err());
}

#[test]
fn invalid_and_oversized_selections_are_never_truncated() {
    assert_eq!(
        ShareIntent::new(EntrySource::Drop, vec![]).validate(),
        Err(IntentValidationError::Empty)
    );
    assert_eq!(
        ShareIntent::new(EntrySource::Drop, vec![PathBuf::from("relative")]).validate(),
        Err(IntentValidationError::RelativePath)
    );
    let mut intent = ShareIntent::new(
        EntrySource::FileManager,
        vec![root("file"); MAX_SELECTED_ROOTS],
    );
    assert!(intent.validate().is_ok());
    intent.roots.push(root("extra"));
    assert_eq!(intent.validate(), Err(IntentValidationError::TooManyRoots));
    assert!(protocol::decode::<Activation>(&vec![0; protocol::MAX_MESSAGE_BYTES + 1]).is_err());
}

#[test]
fn empty_startup_selection_and_conflicting_modes_preserve_launch_kind() {
    let cwd = root("invoker");
    for (args, expected_kind, expected_message) in [
        (
            vec!["--live-share"],
            launch::LaunchKind::UserFacing,
            "Select at least one file or folder",
        ),
        (
            vec!["--dispatch"],
            launch::LaunchKind::UserFacing,
            "Missing dispatcher endpoint",
        ),
        (
            vec!["--compact", "--dispatch", "not-a-uuid"],
            launch::LaunchKind::UserFacing,
            "--dispatch cannot be combined with other launch flags",
        ),
        (
            vec!["--dispatch", "--host-check"],
            launch::LaunchKind::UserFacing,
            "Invalid dispatcher endpoint",
        ),
        (
            vec!["--preview", "--live-share", "file"],
            launch::LaunchKind::UserFacing,
            "--live-share cannot be combined with --preview",
        ),
        (
            vec!["--preview", "--file-manager-share", "file"],
            launch::LaunchKind::UserFacing,
            "--file-manager-share cannot be combined with --preview",
        ),
        (
            vec!["--share-delay-ms=0"],
            launch::LaunchKind::UserFacing,
            "--share-delay-ms can only be used with --preview",
        ),
        (
            vec!["--share-delay-ms=0", "--live-share", "file"],
            launch::LaunchKind::UserFacing,
            "--share-delay-ms can only be used with --preview",
        ),
        (
            vec!["--share-delay-ms=0", "--file-manager-share", "file"],
            launch::LaunchKind::UserFacing,
            "--share-delay-ms can only be used with --preview",
        ),
        (
            vec!["--share-delay-ms=invalid", "--host-check"],
            launch::LaunchKind::UserFacing,
            "--share-delay-ms requires an unsigned integer",
        ),
        (
            vec!["--compact", "--host-check"],
            launch::LaunchKind::UserFacing,
            "--host-check cannot be combined with other launch flags",
        ),
        (
            vec!["--preview", "--host-check"],
            launch::LaunchKind::UserFacing,
            "--host-check cannot be combined with other launch flags",
        ),
        (
            vec!["--compact", "--identity-check", "extra"],
            launch::LaunchKind::UserFacing,
            "--identity-check cannot be combined with other launch flags",
        ),
        (
            vec!["--unknown"],
            launch::LaunchKind::UserFacing,
            "Unsupported launch argument: --unknown",
        ),
        (
            vec!["--host-check", "file"],
            launch::LaunchKind::Diagnostic,
            "Unexpected arguments after the launch mode",
        ),
        (
            vec!["--identity-check", "extra"],
            launch::LaunchKind::Diagnostic,
            "Unexpected arguments after the launch mode",
        ),
    ] {
        let os_args: Vec<OsString> = args.into_iter().map(OsString::from).collect();
        let standard = inspect_standard(os_args);
        assert_eq!(standard.kind(), expected_kind);
        let error = standard.parse(&cwd).err().expect("parse error");
        assert_eq!(error.kind, expected_kind);
        assert_eq!(error.message, expected_message);
    }

    for diagnostic_args in [vec!["--host-check"], vec!["--identity-check"]] {
        let os_args: Vec<OsString> = diagnostic_args.into_iter().map(OsString::from).collect();
        let standard = inspect_standard(os_args);
        assert_eq!(standard.kind(), launch::LaunchKind::Diagnostic);
        let parsed = standard.parse(&cwd).unwrap();
        assert_eq!(parsed.kind(), launch::LaunchKind::Diagnostic);
    }

    for (preview_args, expected_compact, expected_delay_ms) in [
        (vec!["--preview", "--share-delay-ms=250"], false, 250),
        (
            vec!["--share-delay-ms=250", "--compact", "--preview"],
            true,
            250,
        ),
    ] {
        let os_args: Vec<OsString> = preview_args.into_iter().map(OsString::from).collect();
        let standard = inspect_standard(os_args);
        assert_eq!(standard.kind(), launch::LaunchKind::UserFacing);
        assert!(matches!(
            standard.parse(&cwd).unwrap(),
            launch::Launch::Preview { compact, delay_ms }
                if compact == expected_compact && delay_ms == expected_delay_ms
        ));
    }

    let literal_flag_file = ["--live-share", "--host-check"].map(OsString::from);
    let standard = inspect_standard(literal_flag_file);
    assert_eq!(standard.kind(), launch::LaunchKind::UserFacing);
    assert_eq!(
        standard.parse(&cwd).unwrap().kind(),
        launch::LaunchKind::UserFacing
    );
}

#[test]
fn file_manager_empty_or_non_local_selections_return_actionable_errors() {
    let cwd = root("invoker");
    for (args, expected_message) in [
        (
            vec!["--file-manager-share"],
            "No local files or folders were received. Please select local files or folders and try again.",
        ),
        (
            vec!["--compact", "--file-manager-share"],
            "No local files or folders were received. Please select local files or folders and try again.",
        ),
        (
            vec!["--file-manager-share", ""],
            "One or more selected items are not local files or folders. Please select local files or folders and try again.",
        ),
        (
            vec!["--file-manager-share", "local.txt", ""],
            "One or more selected items are not local files or folders. Please select local files or folders and try again.",
        ),
        (vec!["--live-share"], "Select at least one file or folder"),
        (vec!["--live-share", ""], "A selected path is empty"),
    ] {
        let os_args: Vec<OsString> = args.into_iter().map(OsString::from).collect();
        let standard = inspect_standard(os_args);
        assert_eq!(standard.kind(), launch::LaunchKind::UserFacing);
        let error = standard.parse(&cwd).err().expect("selection error");
        assert_eq!(error.kind, launch::LaunchKind::UserFacing);
        assert_eq!(error.message, expected_message);
    }
}

#[test]
fn dispatch_endpoint_and_startup_inspect_split_valid_dispatch_only() {
    let valid_id = uuid::Uuid::new_v4().to_string();
    let cwd = root("invoker");

    let valid_args: Vec<OsString> = ["--dispatch", valid_id.as_str()]
        .into_iter()
        .map(OsString::from)
        .collect();
    assert_eq!(
        launch::dispatch_endpoint(&valid_args).as_deref(),
        Some(valid_id.as_str())
    );
    assert!(matches!(
        launch::inspect(valid_args),
        launch::StartupMode::Dispatch { endpoint } if endpoint == valid_id
    ));

    for (malformed_dispatch, expected_message) in [
        (vec!["--dispatch"], "Missing dispatcher endpoint"),
        (
            vec!["--dispatch", "not-a-uuid"],
            "Invalid dispatcher endpoint",
        ),
        (
            vec!["--dispatch", valid_id.as_str(), "extra"],
            "Unexpected arguments after the launch mode",
        ),
        (
            vec!["--compact", "--dispatch", valid_id.as_str()],
            "--dispatch cannot be combined with other launch flags",
        ),
        (
            vec!["--preview", "--dispatch", valid_id.as_str()],
            "--dispatch cannot be combined with other launch flags",
        ),
        (
            vec!["--share-delay-ms=0", "--dispatch", valid_id.as_str()],
            "--dispatch cannot be combined with other launch flags",
        ),
        (
            vec!["--share-delay-ms=invalid", "--dispatch", valid_id.as_str()],
            "--share-delay-ms requires an unsigned integer",
        ),
    ] {
        let os_args: Vec<OsString> = malformed_dispatch.into_iter().map(OsString::from).collect();
        assert_eq!(launch::dispatch_endpoint(&os_args), None);
        let error = inspect_standard(os_args).parse(&cwd).err().unwrap();
        assert_eq!(error.message, expected_message);
        assert_eq!(error.kind, launch::LaunchKind::UserFacing);
    }

    let positional_dispatch = vec![
        OsString::from("--live-share"),
        OsString::from("--dispatch"),
        OsString::from(&valid_id),
    ];
    assert_eq!(launch::dispatch_endpoint(&positional_dispatch), None);
    assert!(matches!(
        inspect_standard(positional_dispatch).parse(&cwd).unwrap(),
        launch::Launch::Application {
            activation: Activation::ShareSelection(intent),
            ..
        } if intent.roots == vec![cwd.join("--dispatch"), cwd.join(&valid_id)]
    ));
}

#[test]
fn macos_psn_filtering_strips_launch_flags_without_dropping_positional_paths() {
    assert!(launch::is_macos_psn_arg("-psn_0_123456"));
    assert!(launch::is_macos_psn_arg("-psn_1"));
    assert!(!launch::is_macos_psn_arg("-psn_"));
    assert!(!launch::is_macos_psn_arg("-psn_0_abc"));
    assert!(!launch::is_macos_psn_arg("--psn_0_123"));
    assert!(!launch::is_macos_psn_arg("--compact"));

    let stripped = launch::strip_macos_psn_args(
        ["-psn_0_123456", "--compact", "-psn_1_2"].map(OsString::from),
    );
    assert_eq!(stripped, vec![OsString::from("--compact")]);

    let preserved_paths = launch::strip_macos_psn_args(
        ["-psn_0_99", "--live-share", "-psn_0_file"].map(OsString::from),
    );
    assert_eq!(
        preserved_paths,
        vec![
            OsString::from("--live-share"),
            OsString::from("-psn_0_file")
        ]
    );
}
