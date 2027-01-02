use super::{Command, CommandValidationError, SetupInput};
use crate::{AccountCommand, PreferenceEdit, RelayOperation, supershare::SuperShareInput};

#[test]
fn only_private_reads_depend_on_the_pickup_panel_lifetime() {
    use crate::{PickupAction, PickupMode};
    let generation = 4;
    for pickup in [
        PickupAction::Read { generation },
        PickupAction::Close { generation },
        PickupAction::Open {
            generation,
            mode: PickupMode::Single,
        },
    ] {
        let (reply, panel) = async_channel::bounded(1);
        let command = Command::Pickup {
            operation_id: "share".into(),
            task_id: "task".into(),
            pickup,
            reply,
        };
        assert!(!command.abandoned_pickup_read());
        drop(panel);
        assert_eq!(
            command.abandoned_pickup_read(),
            matches!(pickup, PickupAction::Read { .. })
        );
    }
}

#[test]
fn preference_commands_log_the_action_and_keep_the_address_on_the_wire() {
    let address = "https://relay.example/private?route=query-fixture";
    let cases = [
        (PreferenceEdit::Enable(address.into()), "enable"),
        (PreferenceEdit::Disable(address.into()), "disable"),
        (PreferenceEdit::Remove(address.into()), "remove"),
        (PreferenceEdit::Frontend(address.into()), "frontend"),
    ];
    for (edit, action) in cases {
        let command = Command::Configure {
            operation_id: "share-operation".into(),
            setup: SetupInput {
                id: "preference-setup".into(),
                preference: Some(edit),
                ..SetupInput::default()
            },
        };
        let fields = command.log_fields();
        assert_eq!(fields.command, "configure");
        assert_eq!(fields.action, Some(action));
        assert_eq!(fields.operation_id, Some("share-operation"));
        assert_eq!(fields.setup_id, Some("preference-setup"));
        assert!(!format!("{fields:?}").contains("query-fixture"));
        let wire = serde_json::to_value(&command).unwrap();
        assert_eq!(
            wire["setup"]["preference"],
            serde_json::json!({ "action": action, "value": address })
        );
    }

    for (enabled, expected_value) in [(true, "on"), (false, "off")] {
        let command = Command::Configure {
            operation_id: "share-operation".into(),
            setup: SetupInput {
                id: "preference-setup".into(),
                preference: Some(PreferenceEdit::CommunityNodes(enabled)),
                ..SetupInput::default()
            },
        };
        let fields = command.log_fields();
        assert_eq!(fields.command, "configure");
        assert_eq!(fields.action, Some("community_nodes"));
        let wire = serde_json::to_value(&command).unwrap();
        assert_eq!(
            wire["setup"]["preference"],
            serde_json::json!({ "action": "community_nodes", "value": expected_value })
        );
    }
}

#[test]
fn credential_commands_project_only_diagnostic_fields() {
    let account = |account| Command::Account {
        operation_id: "account-operation".into(),
        account,
    };
    let cases = [
        (
            account(AccountCommand::Login {
                username: "user".into(),
                password: "login-secret-fixture".into(),
            }),
            "login",
            "/account/password",
            "login-secret-fixture",
        ),
        (
            account(AccountCommand::Password {
                account_id: "target-account".into(),
                username: "user".into(),
                password: "new-password-fixture".into(),
            }),
            "password",
            "/account/password",
            "new-password-fixture",
        ),
        (
            account(AccountCommand::Verify {
                delivery_revision: 7.try_into().unwrap(),
                code: "email-code-fixture".into(),
            }),
            "verify",
            "/account/code",
            "email-code-fixture",
        ),
        (
            account(AccountCommand::Revoke {
                account_id: "target-account".into(),
                credential: "credential-id-fixture".into(),
            }),
            "revoke",
            "/account/credential",
            "credential-id-fixture",
        ),
    ];
    for (command, action, pointer, secret) in cases {
        let fields = command.log_fields();
        assert_eq!(fields.command, "account");
        assert_eq!(fields.action, Some(action));
        assert_eq!(fields.operation_id, Some("account-operation"));
        assert!(!format!("{fields:?}").contains(secret));
        let request = serde_json::to_value(&command).unwrap();
        assert_eq!(request.pointer(pointer).unwrap(), secret);
        if action == "verify" {
            assert_eq!(request["account"]["delivery_revision"], 7);
        }
        if matches!(action, "password" | "revoke") {
            assert_eq!(request["account"]["account_id"], "target-account");
        }
    }

    let command = Command::Configure {
        operation_id: String::new(),
        setup: SetupInput {
            id: "relay-setup".into(),
            relay_url: "https://relay.example".into(),
            relay_operation: Some(RelayOperation::AddProfile),
            access: super::RelayAccess::Key {
                access_key: "relay-key-fixture".into(),
            },
            ..SetupInput::default()
        },
    };
    let fields = command.log_fields();
    assert_eq!(fields.command, "configure");
    assert_eq!(fields.setup_id, Some("relay-setup"));
    assert!(!format!("{fields:?}").contains("relay-key-fixture"));
    let wire = serde_json::to_value(&command).unwrap();
    assert_eq!(wire["setup"]["relay_operation"], "add");
    assert_eq!(wire["setup"]["access_key"], "relay-key-fixture");
    assert!(wire["setup"].get("replace_setup_id").is_none());
    assert_eq!(
        serde_json::to_value(RelayOperation::AuthorizeDevice).unwrap(),
        "authorize_device"
    );
}

#[test]
fn manual_relay_access_sends_the_key_without_logging_it() {
    let command = Command::Configure {
        operation_id: "share".into(),
        setup: SetupInput {
            id: "new-setup".into(),
            relay_url: "https://relay.example".into(),
            relay_operation: Some(RelayOperation::AddProfile),
            access: super::RelayAccess::Key {
                access_key: "new-key-fixture".into(),
            },
            ..SetupInput::default()
        },
    };
    let fields = command.log_fields();
    assert!(!format!("{fields:?}").contains("new-key-fixture"));
    let wire = serde_json::to_value(&command).unwrap();
    assert_eq!(wire["setup"]["id"], "new-setup");
    assert_eq!(wire["setup"]["access_key"], "new-key-fixture");
}

#[test]
fn installation_commands_bind_the_displayed_attempt_without_logging_secrets() {
    use super::{InstallationDecision, RelayAccess};
    let attempt = "attempt-fixture".to_owned();
    for (action, decision) in [
        (
            "resume",
            InstallationDecision::Resume {
                attempt: attempt.clone(),
            },
        ),
        (
            "restart",
            InstallationDecision::Restart {
                attempt: attempt.clone(),
            },
        ),
        (
            "replace",
            InstallationDecision::Replace {
                attempt: attempt.clone(),
                access_key: "new-key-fixture".into(),
            },
        ),
        (
            "abandon",
            InstallationDecision::Abandon {
                attempt: attempt.clone(),
            },
        ),
    ] {
        let command = Command::Configure {
            operation_id: "share".into(),
            setup: SetupInput {
                access: RelayAccess::Installation(decision),
                ..SetupInput::default()
            },
        };
        let fields = format!("{:?}", command.log_fields());
        assert!(!fields.contains("new-key-fixture") && !fields.contains(&attempt));
        let wire = serde_json::to_value(&command).unwrap();
        assert_eq!(wire["setup"]["installation_action"], action);
        assert_eq!(wire["setup"]["attempt"], attempt);
        assert_eq!(
            wire["setup"]["access_key"].as_str(),
            (action == "replace").then_some("new-key-fixture")
        );
    }
}

#[test]
fn redeem_command_projects_only_diagnostic_fields() {
    const CODE: &str = "WS-REDEEM-SECRET-FIXTURE";
    const KEY: &str = "0123456789abcdef0123456789abcdef";

    let command = Command::RedeemSupershareCode {
        operation_id: "supershare:1".into(),
        supershare: SuperShareInput {
            code: CODE.into(),
            idempotency_key: KEY.into(),
        },
    };
    let fields = command.log_fields();
    assert_eq!(fields.command, "redeem_supershare_code");
    assert_eq!(fields.operation_id, Some("supershare:1"));
    assert_eq!(fields.action, None);
    assert_eq!(fields.setup_id, None);
    assert_eq!(fields.task_id, None);
    let debug = format!("{fields:?}");
    assert!(!debug.contains(CODE));
    assert!(!debug.contains(KEY));

    let wire = serde_json::to_value(&command).unwrap();
    assert_eq!(wire["command"], "redeem_supershare_code");
    assert_eq!(wire["operation_id"], "supershare:1");
    assert_eq!(wire["supershare"]["code"], CODE);
    assert_eq!(wire["supershare"]["idempotency_key"], KEY);
}

#[test]
fn stop_command_logs_operation_id_without_changing_wire_contract() {
    let command = Command::Stop {
        operation_id: "op:live".into(),
        task_id: "engine:1".into(),
    };
    let fields = command.log_fields();
    assert_eq!(fields.command, "stop");
    assert_eq!(fields.operation_id, Some("op:live"));
    assert_eq!(fields.task_id, Some("engine:1"));
    let wire = serde_json::to_value(&command).unwrap();
    assert_eq!(
        wire,
        serde_json::json!({
            "command": "stop",
            "task_id": "engine:1",
        })
    );
}

#[test]
fn receive_commands_never_log_urls_keys_or_paths() {
    const SECRET_URL: &str = "https://share.example/s/abc#SECRET_FRAGMENT_VALUE";
    const SECRET_KEY: &str = "SEPARATE_KEY_VALUE";
    const SECRET_DEST: &str = "C:/Users/Alice/PrivateFolder";
    const SECRET_FILE: &str = "tax-return-2026.pdf";

    let open = Command::ReceiveOpen {
        receive: crate::model::ReceiveWireInput {
            url: SECRET_URL.into(),
            separate_key: SECRET_KEY.into(),
            connectivity: Some(crate::ReceiveConnectivity::RelayOnly),
            ..Default::default()
        },
        pending_id: 7,
    };
    let open_log = format!("{:?}", open.log_fields());
    assert!(!open_log.contains(SECRET_URL));
    assert!(!open_log.contains(SECRET_KEY));
    let open_wire = serde_json::to_value(&open).unwrap();
    assert_eq!(open_wire["command"], "receive_open");
    assert_eq!(open_wire["receive"]["connectivity"], "relay-only");
    assert!(open_wire.get("pending_id").is_none());

    let download = Command::ReceiveDownload {
        origin: crate::DownloadOrigin::Direct,
        operation_id: "receive:7".into(),
        receive: crate::model::ReceiveWireInput {
            session_id: "rs:1".into(),
            destination: SECRET_DEST.into(),
            selection_mode: "paths".into(),
            paths: vec![SECRET_FILE.into()],
            ..Default::default()
        },
        pending_id: 41,
    };
    let dl_fields = download.log_fields();
    assert_eq!(dl_fields.command, "receive_download");
    assert_eq!(dl_fields.action, Some("paths"));
    assert_eq!(dl_fields.operation_id, Some("receive:7"));
    assert_eq!(dl_fields.path_count, Some(1));
    let dl_log = format!("{dl_fields:?}");
    assert!(!dl_log.contains(SECRET_DEST));
    assert!(!dl_log.contains(SECRET_FILE));
    let dl_wire = serde_json::to_value(&download).unwrap();
    assert!(dl_wire.get("pending_id").is_none());

    let nodes_download = Command::ReceiveDownload {
        origin: crate::DownloadOrigin::Checked { revision: 12 },
        operation_id: "receive:8".into(),
        receive: crate::model::ReceiveWireInput {
            session_id: "rs:1".into(),
            destination: SECRET_DEST.into(),
            selection_mode: "nodes".into(),
            include_directory_ids: vec!["0102030405060708090a0b0c0d0e0f10".into()],
            exclude_file_ids: vec!["1112131415161718191a1b1c1d1e1f20".into()],
            display_name: SECRET_FILE.into(),
            ..Default::default()
        },
        pending_id: 42,
    };
    let nodes_fields = nodes_download.log_fields();
    assert_eq!(nodes_fields.command, "receive_download");
    assert_eq!(nodes_fields.action, Some("nodes"));
    assert_eq!(nodes_fields.path_count, Some(2));
    let nodes_log = format!("{nodes_fields:?}");
    assert!(!nodes_log.contains(SECRET_DEST));
    assert!(!nodes_log.contains(SECRET_FILE));
    assert!(!nodes_log.contains("01020304"));
    let nodes_wire = serde_json::to_value(&nodes_download).unwrap();
    assert!(nodes_wire.get("pending_id").is_none());
    assert!(nodes_wire.get("origin").is_none());
    assert!(nodes_wire["receive"].get("origin").is_none());
    assert_eq!(nodes_wire["receive"]["selection_mode"], "nodes");
    assert_eq!(
        nodes_wire["receive"]["include_directory_ids"],
        serde_json::json!(["0102030405060708090a0b0c0d0e0f10"])
    );
    assert_eq!(
        nodes_wire["receive"]["exclude_file_ids"],
        serde_json::json!(["1112131415161718191a1b1c1d1e1f20"])
    );
}

#[test]
fn receive_recovery_and_maintenance_commands_log_safely() {
    const SECRET_DEST: &str = "C:/Users/Alice/PrivateFolder";

    let refresh = Command::ReceiveRefreshRetained {
        receive: crate::model::ReceiveWireInput {
            destination: SECRET_DEST.into(),
            ..Default::default()
        },
    };
    let refresh_fields = refresh.log_fields();
    assert_eq!(refresh_fields.command, "receive_refresh_retained");
    assert!(!format!("{refresh_fields:?}").contains(SECRET_DEST));

    let clear = Command::ReceiveClearCompleted;
    let clear_fields = clear.log_fields();
    assert_eq!(clear_fields.command, "receive_clear_completed");
    let clear_wire = serde_json::to_value(&clear).unwrap();
    assert_eq!(clear_wire["command"], "receive_clear_completed");

    let resume = Command::ReceiveResume {
        restart_checkpoint: Some("one-checkpoint".into()),
        launch: crate::TransferLaunch::from_receive("receive:7", "rs:2"),
        receive: Some(crate::model::ReceiveWireInput {
            connectivity: Some(crate::ReceiveConnectivity::RelayOnly),
            ..Default::default()
        }),
        pending_id: 42,
    };
    let resume_fields = resume.log_fields();
    assert_eq!(resume_fields.command, "receive_resume");
    assert_eq!(resume_fields.action, Some("relay-only"));
    let resume_wire = serde_json::to_value(&resume).unwrap();
    assert_eq!(
        resume_wire,
        serde_json::json!({
            "command": "receive_resume", "operation_id": "receive:7",
            "restart_checkpoint": "one-checkpoint", "receive": { "connectivity": "relay-only" }
        })
    );

    let redownload = Command::ReceiveRedownload {
        discard: crate::DiscardIntent::allow_progress_loss("checkpoint".into()),
        launch: crate::TransferLaunch::from_receive("receive:7", "rs:2"),
        receive: Some(crate::model::ReceiveWireInput {
            connectivity: Some(crate::ReceiveConnectivity::P2pOnly),
            ..Default::default()
        }),
        pending_id: 43,
    };
    let redownload_fields = redownload.log_fields();
    assert_eq!(redownload_fields.command, "receive_redownload");
    assert_eq!(redownload_fields.action, Some("p2p-only"));
    let redownload_wire = serde_json::to_value(&redownload).unwrap();
    assert_eq!(
        redownload_wire,
        serde_json::json!({
            "command": "receive_redownload", "operation_id": "receive:7",
            "receive": { "connectivity": "p2p-only" },
            "discard": { "receive_operation_id": "checkpoint", "policy": "allow_progress_loss" }
        })
    );
    let clear = Command::ReceiveDiscard {
        operation_id: "receive:7".into(),
        discard: crate::DiscardIntent::if_no_progress("checkpoint".into()),
    };
    let wire = serde_json::to_value(clear).unwrap();
    assert_eq!(wire["discard"]["policy"], "if_no_progress");
    assert_eq!(wire["discard"]["receive_operation_id"], "checkpoint");

    let dismiss_error = Command::ReceiveDismissPageError {
        receive: crate::model::ReceiveWireInput {
            session_id: "rs:9".into(),
            ..Default::default()
        },
    };
    let dismiss_fields = dismiss_error.log_fields();
    assert_eq!(dismiss_fields.command, "receive_dismiss_page_error");
    let dismiss_wire = serde_json::to_value(&dismiss_error).unwrap();
    assert_eq!(dismiss_wire["command"], "receive_dismiss_page_error");
    assert_eq!(dismiss_wire["receive"]["session_id"], "rs:9");
}

#[test]
fn oversized_validation_tailors_failure_code_and_message_to_command_kind() {
    let oversized_segment = "long-path-segment/".repeat(20);
    let oversized_paths: Vec<String> = (0..1024)
        .map(|index| format!("{index}/{oversized_segment}file.bin"))
        .collect();

    let create = Command::Create {
        operation_id: "share:1".into(),
        paths: oversized_paths.clone(),
    };
    assert_eq!(
        create.validate(),
        Err(CommandValidationError::RequestTooLarge)
    );

    let receive_download = Command::ReceiveDownload {
        origin: crate::DownloadOrigin::Checked { revision: 13 },
        operation_id: "receive:1".into(),
        receive: crate::model::ReceiveWireInput {
            session_id: "rs:1".into(),
            destination: "/tmp/downloads".into(),
            selection_mode: "paths".into(),
            paths: oversized_paths,
            ..Default::default()
        },
        pending_id: 44,
    };
    let download_error = receive_download
        .validate()
        .expect_err("oversized receive_download must fail")
        .into_failure();
    assert_eq!(
        download_error.code,
        crate::Failure::CODE_RECEIVE_SELECTION_TOO_LARGE
    );
    assert!(download_error.message.contains("download"));
    assert!(!download_error.message.contains("share"));

    let receive_open = Command::ReceiveOpen {
        receive: crate::model::ReceiveWireInput {
            url: "a".repeat(300 * 1024),
            ..Default::default()
        },
        pending_id: 1,
    };
    let open_error = receive_open
        .validate()
        .expect_err("oversized receive_open must fail")
        .into_failure();
    assert_eq!(open_error.code, crate::Failure::CODE_REQUEST_TOO_LARGE);
    assert!(!open_error.message.contains("share"));
    assert!(!open_error.message.contains("containing folder"));
}

#[test]
fn pickup_normalizes_only_complete_codes_and_keeps_them_out_of_logs() {
    use crate::{
        PickupCode, PickupEntry, PickupInputKind, ReceiveConnectivity, ReceiveOpenInput,
        supershare::tests::test_controller,
    };
    for text in ["0", "042 193-60", "0421936059"] {
        assert_eq!(PickupCode::input_kind(text), PickupInputKind::WrongLength);
        assert!(PickupCode::from_input(text).is_none());
    }
    for text in [
        "",
        "—",
        "https://example.com/042193605",
        "link 042193605",
        "０42193605",
        "042/193/605",
        "042193605!",
    ] {
        assert_eq!(PickupCode::input_kind(text), PickupInputKind::Other);
        assert!(PickupCode::from_input(text).is_none());
    }
    let (controller, receiver) = test_controller();
    let code = PickupCode::from_input("\u{feff}042\u{202f}193—605\n").unwrap();
    assert!(controller.receive_open(ReceiveOpenInput::Pickup {
        code,
        entry: PickupEntry::Configured,
        connectivity: ReceiveConnectivity::Auto,
    }));
    let request = receiver.try_recv().unwrap();
    assert!(!format!("{:?}", request.log_fields()).contains("042193605"));
    let wire = serde_json::to_value(&request).unwrap();
    assert_eq!(
        wire["receive"]["pickup"],
        serde_json::json!({"code":"042193605", "entry":"configured"})
    );
    assert!(wire["receive"].get("url").is_none());
}
