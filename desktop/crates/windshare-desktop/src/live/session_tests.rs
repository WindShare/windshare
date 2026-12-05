use super::{RuntimeNotice, select_runtime_notice};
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
fn select_runtime_notice_suppresses_only_matching_config_failure() {
    let empty_env = empty_env_config();
    let command_error = failure_with(empty_env.clone());

    assert_eq!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            Some(&empty_env),
            Language::English,
        ),
        None
    );

    assert!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            None,
            Language::English,
        )
        .is_some()
    );

    let other_config = ConfigFailure {
        kind: ConfigFailureKind::NotFound,
        path: Some("/tmp/missing.json".into()),
        ..empty_env.clone()
    };
    assert!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            Some(&other_config),
            Language::English,
        )
        .is_some()
    );

    assert_eq!(
        select_runtime_notice(
            Some("local failure"),
            Some(&command_error),
            &Connection::Connected,
            Some(&empty_env),
            Language::English,
        ),
        Some(RuntimeNotice {
            message: "local failure".into(),
            dismissible: true,
        })
    );

    assert_eq!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Closed(Err("host closed".into())),
            Some(&empty_env),
            Language::English,
        ),
        Some(RuntimeNotice {
            message: "host closed".into(),
            dismissible: false,
        })
    );
}
