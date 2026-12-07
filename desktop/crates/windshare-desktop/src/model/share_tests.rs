use super::*;
use windshare_host::{
    BlockingReason, ConfigAccessOp, ConfigFailure, ConfigPathOrigin, ShareAuthorization,
};

fn config_error(kind: ConfigFailureKind) -> ShareError {
    ShareError::Config(ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind,
        origin: ConfigPathOrigin::Environment,
        path: Some("/tmp/windshare-config.json".into()),
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    })
}

fn share_with(state: ShareState) -> Share {
    Share {
        id: 7,
        source: ShareSource::Native {
            operation_id: "op-7".into(),
        },
        name: "release.tar.gz".into(),
        contents: ShareContents::Selected(1),
        size: Some("4.2 MiB".into()),
        age: ShareAge::JUST_NOW,
        tone: Tone::Mint,
        symbol: Icon::File,
        omissions: None,
        state,
    }
}

fn repair_settings_share(error: Option<ShareError>) -> Share {
    share_with(ShareState::AwaitingConfiguration {
        blocking: CreationBlock {
            reason: BlockingReason::SettingsUnavailable,
            recovery: RecoveryAction::RepairSettings,
            retry_at_ms: None,
        },
        error,
    })
}

#[test]
fn empty_env_path_requires_restart_and_maps_control_to_cancel() {
    let share = repair_settings_share(Some(config_error(ConfigFailureKind::EmptyEnvPath)));
    let recovery = share.configuration_recovery();

    assert_eq!(recovery, Some(ConfigurationRecovery::RestartRequired));
    assert!(!recovery.unwrap().can_configure());
    assert!(!recovery.unwrap().can_retry_saved_settings());
    assert!(!recovery.unwrap().uses_reason_caption());
    assert!(matches!(
        share.control(),
        (Text::Cancel, Icon::Close, Action::StopShare(7))
    ));
}

#[test]
fn filesystem_and_commit_failures_retry_without_settings_file_prefix() {
    for kind in [
        ConfigFailureKind::NotRegularFile,
        ConfigFailureKind::ParentNotDirectory,
        ConfigFailureKind::CorruptCommit,
    ] {
        let share = repair_settings_share(Some(config_error(kind)));
        let recovery = share.configuration_recovery();

        assert_eq!(
            recovery,
            Some(ConfigurationRecovery::RetryAfterFilesystemRepair),
            "unexpected recovery for {kind:?}"
        );
        assert!(!recovery.unwrap().can_configure());
        assert!(recovery.unwrap().can_retry_saved_settings());
        assert!(!recovery.unwrap().uses_reason_caption());
        assert!(matches!(
            share.control(),
            (
                Text::RetryConnection,
                Icon::Refresh,
                Action::UseSavedSettings(7)
            )
        ));
    }
}

#[test]
fn unreadable_and_invalid_settings_files_retry_with_repair_guidance() {
    let cases = [
        Some(config_error(ConfigFailureKind::PermissionDenied)),
        Some(config_error(ConfigFailureKind::StorageIo)),
        Some(config_error(ConfigFailureKind::Oversized)),
        Some(config_error(ConfigFailureKind::RepeatedMember)),
        Some(config_error(ConfigFailureKind::InvalidRelay)),
        Some(config_error(ConfigFailureKind::InvalidFrontend)),
        Some(config_error(ConfigFailureKind::InvalidContent)),
        Some(ShareError::Message("unstructured load error".into())),
        None,
    ];
    for error in cases {
        let share = repair_settings_share(error);
        let recovery = share.configuration_recovery();

        assert_eq!(
            recovery,
            Some(ConfigurationRecovery::RetryAfterSettingsRepair)
        );
        assert!(!recovery.unwrap().can_configure());
        assert!(recovery.unwrap().can_retry_saved_settings());
        assert!(recovery.unwrap().uses_reason_caption());
        assert!(matches!(
            share.control(),
            (
                Text::RetryConnection,
                Icon::Refresh,
                Action::UseSavedSettings(7)
            )
        ));
    }
}

#[test]
fn missing_explicit_settings_file_stays_configurable_and_retryable() {
    let share = repair_settings_share(Some(config_error(ConfigFailureKind::NotFound)));
    let recovery = share.configuration_recovery();

    assert_eq!(
        recovery,
        Some(ConfigurationRecovery::ConfigureOrRetrySettings)
    );
    assert!(recovery.unwrap().can_configure());
    assert!(recovery.unwrap().can_retry_saved_settings());
    assert!(recovery.unwrap().uses_reason_caption());
    assert!(matches!(
        share.control(),
        (
            Text::SharingSetup,
            Icon::Settings,
            Action::ConfigureShare(7)
        )
    ));
}

#[test]
fn non_settings_configuration_blocks_preserve_setup_control() {
    for (reason, recovery_action) in [
        (
            BlockingReason::ConfigurationRequired,
            RecoveryAction::Configure,
        ),
        (BlockingReason::FrontendRequired, RecoveryAction::Configure),
        (BlockingReason::Unprovisioned, RecoveryAction::Configure),
        (
            BlockingReason::InvalidNetworkConfiguration,
            RecoveryAction::ReplaceBuild,
        ),
        (
            BlockingReason::TrustStateUnreadable,
            RecoveryAction::RepairTrustState,
        ),
        (
            BlockingReason::TrustStateInvalid,
            RecoveryAction::RepairTrustState,
        ),
        (
            BlockingReason::TrustStateUnwritable,
            RecoveryAction::RepairTrustState,
        ),
    ] {
        let share = share_with(ShareState::AwaitingConfiguration {
            blocking: CreationBlock {
                reason,
                recovery: recovery_action,
                retry_at_ms: None,
            },
            error: None,
        });
        let recovery = share.configuration_recovery();

        assert_eq!(
            recovery,
            Some(ConfigurationRecovery::Configure),
            "unexpected recovery for {reason:?}/{recovery_action:?}"
        );
        assert!(recovery.unwrap().can_configure());
        assert!(!recovery.unwrap().can_retry_saved_settings());
        assert!(recovery.unwrap().uses_reason_caption());
        assert!(matches!(
            share.control(),
            (
                Text::SharingSetup,
                Icon::Settings,
                Action::ConfigureShare(7)
            )
        ));
    }
}

#[test]
fn non_configuration_states_have_no_configuration_recovery() {
    let network = share_with(ShareState::AwaitingNetwork {
        blocking: CreationBlock {
            reason: BlockingReason::DirectoryUnavailable,
            recovery: RecoveryAction::Retry,
            retry_at_ms: None,
        },
        error: None,
    });
    assert_eq!(network.configuration_recovery(), None);
    assert!(matches!(
        network.control(),
        (Text::RetryConnection, Icon::Refresh, Action::ResumeShare(7))
    ));

    let auth = share_with(ShareState::AwaitingAuthorization(
        ShareAuthorization::Official,
    ));
    assert_eq!(auth.configuration_recovery(), None);
    assert!(matches!(
        auth.control(),
        (
            Text::AuthorizationRequired,
            Icon::Settings,
            Action::ConfigureShare(7)
        )
    ));
}

#[test]
fn stopping_shares_present_as_ended_and_immediately_repeatable() {
    let stopped = share_with(ShareState::Stopping { cancelled: false });
    assert!(stopped.finished());
    assert!(!stopped.has_link_stage());
    assert!(!stopped.live());
    assert!(matches!(
        stopped.status(),
        (Text::ShareStopped, Tone::Neutral)
    ));
    assert!(matches!(
        stopped.control(),
        (Text::ShareAgain, Icon::Refresh, Action::ShareAgain(7))
    ));

    let cancelled = share_with(ShareState::Stopping { cancelled: true });
    assert!(cancelled.finished());
    assert!(!cancelled.has_link_stage());
    assert!(matches!(
        cancelled.status(),
        (Text::ShareCancelled, Tone::Neutral)
    ));
    assert!(matches!(
        cancelled.control(),
        (Text::ShareAgain, Icon::Refresh, Action::ShareAgain(7))
    ));

    let preparing = share_with(ShareState::Preparing { error: None });
    assert!(!preparing.finished());
    assert!(preparing.has_link_stage());
}

#[test]
fn invalid_name_and_filesystem_root_failures_require_new_selection_and_reveal_offenders() {
    let mut invalid_name = share_with(ShareState::Failed {
        error: Some(ShareError::SourceInvalidName {
            path: Some("C:\\work\\invoice\u{200B}.pdf".into()),
            detail: Some(windshare_host::SourceInvalidName::ControlOrFormat {
                code_point: Some("U+200B".into()),
            }),
        }),
        authorization: None,
    });
    invalid_name.name = "invoice\u{200B}.pdf".into();
    assert!(invalid_name.requires_new_selection());
    assert_eq!(invalid_name.display_name(), r"invoice\u{200B}.pdf");
    assert!(matches!(
        invalid_name.control(),
        (Text::NewShare, Icon::Plus, Action::NewShare)
    ));

    let root = share_with(ShareState::Failed {
        error: Some(ShareError::SourceFilesystemRoot {
            path: Some(r"D:\".into()),
        }),
        authorization: None,
    });
    assert!(root.requires_new_selection());
    assert!(matches!(
        root.control(),
        (Text::NewShare, Icon::Plus, Action::NewShare)
    ));

    for error in [
        ShareError::SelectionCollision {
            first_path: r"C:\a\report.pdf".into(),
            second_path: r"D:\b\Report.pdf".into(),
        },
        ShareError::from_failure(
            &windshare_host::Failure::new(
                windshare_host::Failure::CODE_SHARE_SELECTION_TOO_LARGE,
                "raw fallback",
            ),
            false,
        ),
        ShareError::SourceUnsupported {
            path: Some("/tmp/loop-link".into()),
        },
    ] {
        let non_retryable = share_with(ShareState::Failed {
            error: Some(error),
            authorization: None,
        });
        assert!(non_retryable.requires_new_selection());
        assert!(matches!(
            non_retryable.control(),
            (Text::NewShare, Icon::Plus, Action::NewShare)
        ));
    }

    let flag = "🏴\u{E0067}\u{E0062}\u{E0065}\u{E006E}\u{E0067}\u{E007F}";
    let mut unavailable = share_with(ShareState::Failed {
        error: Some(ShareError::SourceUnavailable {
            path: Some(format!(r"C:\work\{flag}")),
        }),
        authorization: None,
    });
    unavailable.name = flag.into();
    assert!(!unavailable.requires_new_selection());
    assert_eq!(unavailable.display_name(), flag);
    assert!(matches!(
        unavailable.control(),
        (Text::ShareAgain, Icon::Refresh, Action::ShareAgain(7))
    ));
}

#[test]
fn share_age_description_delegates_created_and_elapsed_variants() {
    use std::time::{Duration, SystemTime};

    let now = SystemTime::UNIX_EPOCH + Duration::from_hours(48);

    assert_eq!(
        ShareAge::JUST_NOW.description(Language::English),
        "just now"
    );
    assert_eq!(
        ShareAge::Yesterday.description(Language::SimplifiedChinese),
        "昨天"
    );
    assert_eq!(
        ShareAge::Elapsed(Duration::ZERO).description(Language::English),
        "just now"
    );
    assert_eq!(
        ShareAge::Elapsed(Duration::from_mins(12)).description(Language::English),
        "12 minutes ago"
    );
    assert_eq!(
        ShareAge::Elapsed(Duration::from_hours(1)).description(Language::English),
        "1 hour ago"
    );
    assert_eq!(
        ShareAge::Elapsed(Duration::from_hours(24)).description(Language::SimplifiedChinese),
        "1 天前"
    );

    let future = now + Duration::from_hours(1);
    assert_eq!(
        ShareAge::CreatedAt(future).description_at(now, Language::English),
        "just now"
    );
    let two_hours_ago = now - Duration::from_mins(125);
    assert_eq!(
        ShareAge::CreatedAt(two_hours_ago).description_at(now, Language::English),
        "2 hours ago"
    );
    assert_eq!(
        ShareAge::CreatedAt(two_hours_ago).description_at(now, Language::SimplifiedChinese),
        "2 小时前"
    );
}
