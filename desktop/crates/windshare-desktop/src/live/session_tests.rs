use super::{RuntimeNotice, select_runtime_notices};
use crate::localization::Language;
use windshare_host::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigPathOrigin, Connection, Failure,
};

fn empty_env_config() -> ConfigFailure {
    ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::EmptyEnvPath,
        origin: ConfigPathOrigin::Environment,
        path: None,
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    }
}

fn failure_with(config: ConfigFailure) -> Failure {
    Failure {
        code: "settings_unavailable".into(),
        message: "raw".into(),
        engine_code: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: Some(Box::new(config)),
    }
}

#[test]
fn select_runtime_notices_suppresses_only_matching_config_failure() {
    let empty_env = empty_env_config();
    let command_error = failure_with(empty_env.clone());

    assert_eq!(
        select_runtime_notices(
            Some(&command_error),
            &Connection::Connected,
            Some(&empty_env),
            Language::English,
        ),
        Vec::new()
    );

    assert_eq!(
        select_runtime_notices(
            Some(&command_error),
            &Connection::Connected,
            None,
            Language::English,
        )
        .len(),
        1
    );

    let other_config = ConfigFailure {
        kind: ConfigFailureKind::NotFound,
        path: Some("/tmp/missing.json".into()),
        ..empty_env.clone()
    };
    assert_eq!(
        select_runtime_notices(
            Some(&command_error),
            &Connection::Connected,
            Some(&other_config),
            Language::English,
        )
        .len(),
        1
    );

    assert_eq!(
        select_runtime_notices(
            Some(&command_error),
            &Connection::Closed(Err(windshare_host::HostFailure::ReleaseUnconfirmed(
                "host closed".into()
            ))),
            Some(&empty_env),
            Language::English,
        ),
        vec![RuntimeNotice {
            message: "host closed".into(),
            dismissible: false,
        }]
    );
}

#[test]
fn select_runtime_notices_keeps_closed_host_visible_ahead_of_command_error() {
    let command_error = failure_with(empty_env_config());
    let notices = select_runtime_notices(
        Some(&command_error),
        &Connection::Closed(Err(windshare_host::HostFailure::ReleaseUnconfirmed(
            "host closed".into(),
        ))),
        None,
        Language::English,
    );

    assert_eq!(
        notices,
        vec![
            RuntimeNotice {
                message: "host closed".into(),
                dismissible: false,
            },
            RuntimeNotice {
                message: Language::English.failure_message(&command_error),
                dismissible: true,
            },
        ]
    );
}
