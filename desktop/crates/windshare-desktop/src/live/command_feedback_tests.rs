use super::RuntimeNotice;
use super::{Model, Page, RefreshSource, SettingsSection, select_runtime_notices};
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
fn notices_keep_closed_host_and_suppress_only_the_visible_config() {
    let config = empty_env_config();
    let failure = failure_with(config.clone());
    let mut model = Model {
        connection: Connection::Closed(Err("host closed".into())),
        ..Model::default()
    };
    model
        .refresh_failures
        .insert(RefreshSource::Preferences, failure.clone());
    model
        .refresh_failures
        .insert(RefreshSource::AccountSelection, failure.clone());
    let notices = |shown: Option<&ConfigFailure>| {
        select_runtime_notices(&model, Page::Settings, SettingsSection::Account, shown, &[])
    };
    assert_eq!(
        notices(Some(&config)),
        vec![RuntimeNotice::Closed("host closed")]
    );
    let other = ConfigFailure {
        kind: ConfigFailureKind::NotFound,
        path: Some("/tmp/missing.json".into()),
        ..config
    };
    let expected = vec![
        RuntimeNotice::Closed("host closed"),
        RuntimeNotice::Refresh(&failure),
    ];
    assert_eq!(notices(None), expected);
    assert_eq!(notices(Some(&other)), expected);
}

#[test]
fn background_failures_follow_the_affected_workflow() {
    let mut model = Model::default();
    model.refresh_failures.insert(
        RefreshSource::Preferences,
        Failure::new("unavailable", "preferences"),
    );
    model.refresh_failures.insert(
        RefreshSource::RetainedRequest,
        Failure::new("invalid_destination", "retained"),
    );
    let preferences = &model.refresh_failures[&RefreshSource::Preferences];
    let retained = &model.refresh_failures[&RefreshSource::RetainedRequest];
    let notices = |page, shown| {
        select_runtime_notices(&model, page, SettingsSection::Network, None, &[shown])
    };
    assert_eq!(
        notices(Page::Settings, None),
        vec![RuntimeNotice::Refresh(preferences)]
    );
    assert_eq!(
        notices(Page::Share, Some(retained)),
        vec![RuntimeNotice::Refresh(preferences)]
    );
    assert_eq!(notices(Page::Share, Some(preferences)), Vec::new());
    assert_eq!(
        notices(Page::Transfers, None),
        vec![RuntimeNotice::Refresh(retained)]
    );
    assert_eq!(
        notices(Page::Receive, None),
        vec![RuntimeNotice::Refresh(retained)]
    );
    assert_eq!(notices(Page::Shares, None), Vec::new());
    assert_eq!(
        select_runtime_notices(
            &model,
            Page::Share,
            SettingsSection::Network,
            None,
            &[Some(retained), Some(preferences)]
        ),
        Vec::new()
    );
}
