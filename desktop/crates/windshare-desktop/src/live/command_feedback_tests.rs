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
        RuntimeNotice::Refresh(RefreshSource::Preferences, &failure),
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
        vec![RuntimeNotice::Refresh(
            RefreshSource::Preferences,
            preferences
        )]
    );
    assert_eq!(
        notices(Page::Share, Some(retained)),
        vec![RuntimeNotice::Refresh(
            RefreshSource::Preferences,
            preferences
        )]
    );
    assert_eq!(notices(Page::Share, Some(preferences)), Vec::new());
    assert_eq!(
        notices(Page::Transfers, None),
        vec![RuntimeNotice::Refresh(
            RefreshSource::RetainedRequest,
            retained
        )]
    );
    assert_eq!(
        notices(Page::Receive, None),
        vec![RuntimeNotice::Refresh(
            RefreshSource::RetainedRequest,
            retained
        )]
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

#[test]
fn externally_repaired_settings_are_rechecked_once_when_admission_recovers() {
    use super::should_recheck_preferences;
    use windshare_host::{Operation, OperationState, Share};
    let mut before = Model::default();
    before
        .refresh_failures
        .insert(RefreshSource::Preferences, failure_with(empty_env_config()));
    let mut current = before.clone();
    let operation = |state: serde_json::Value| {
        let mut data = state;
        data["operation_id"] = "share".into();
        Operation {
            id: "share".into(),
            paths: Vec::new(),
            state: OperationState::Accepted(Box::new(
                serde_json::from_value::<Share>(data).unwrap(),
            )),
        }
    };
    current
        .operations
        .push(operation(serde_json::json!({"state":"admitting"})));
    assert!(!should_recheck_preferences(&before, &current));
    let mut live = current.clone();
    live.operations[0] =
        operation(serde_json::json!({"state":"sharing","task_id":"t","url":"https://example.org"}));
    assert!(should_recheck_preferences(&before, &live));
    assert!(should_recheck_preferences(&current, &live));
    assert!(!should_recheck_preferences(&live, &live));
    live.refresh_failures.clear();
    assert!(!should_recheck_preferences(&current, &live));
}
