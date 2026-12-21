use super::{
    Model, Page, RefreshFailure, RefreshNotices, RefreshSource, RuntimeNotice, SettingsSection,
};
use windshare_host::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigPathOrigin, Connection, Failure,
    HostFailure,
};

fn active(model: &Model, source: RefreshSource) -> &RefreshFailure {
    model
        .refresh_failures
        .active()
        .find(|(key, _)| *key == source)
        .unwrap()
        .1
}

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
        connection_problem: None,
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
    let host_failure = HostFailure::ReleaseUnconfirmed("host closed".into());
    let mut model = Model {
        connection: Connection::Closed(Err(host_failure.clone())),
        ..Model::default()
    };
    model
        .refresh_failures
        .update(RefreshSource::Preferences, Some(failure.clone()));
    model
        .refresh_failures
        .update(RefreshSource::AccountSelection, Some(failure));
    let notices = |shown: Option<&ConfigFailure>| {
        RefreshNotices::default().select(
            &model,
            Page::Settings,
            SettingsSection::Account,
            shown,
            &[],
        )
    };
    assert_eq!(
        notices(Some(&config)),
        vec![RuntimeNotice::Closed(&host_failure)]
    );
    let other = ConfigFailure {
        kind: ConfigFailureKind::NotFound,
        path: Some("/tmp/missing.json".into()),
        ..config
    };
    let expected = vec![
        RuntimeNotice::Closed(&host_failure),
        RuntimeNotice::Refresh(
            RefreshSource::Preferences,
            active(&model, RefreshSource::Preferences),
        ),
    ];
    assert_eq!(notices(None), expected);
    assert_eq!(notices(Some(&other)), expected);
}

#[test]
fn background_failures_follow_the_affected_workflow() {
    let mut model = Model::default();
    model.refresh_failures.update(
        RefreshSource::Preferences,
        Some(Failure::new("unavailable", "preferences")),
    );
    model.refresh_failures.update(
        RefreshSource::RetainedRequest,
        Some(Failure::new("invalid_destination", "retained")),
    );
    let preferences = active(&model, RefreshSource::Preferences);
    let retained = active(&model, RefreshSource::RetainedRequest);
    let notices = |page, shown| {
        RefreshNotices::default().select(&model, page, SettingsSection::Network, None, &[shown])
    };
    assert_eq!(
        notices(Page::Settings, None),
        vec![RuntimeNotice::Refresh(
            RefreshSource::Preferences,
            preferences
        )]
    );
    assert_eq!(
        notices(Page::Share, Some(retained.error.as_ref())),
        vec![RuntimeNotice::Refresh(
            RefreshSource::Preferences,
            preferences
        )]
    );
    assert_eq!(
        notices(Page::Share, Some(preferences.error.as_ref())),
        Vec::new()
    );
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
        RefreshNotices::default().select(
            &model,
            Page::Share,
            SettingsSection::Network,
            None,
            &[
                Some(retained.error.as_ref()),
                Some(preferences.error.as_ref())
            ]
        ),
        Vec::new()
    );
}

#[test]
fn dismissal_lasts_only_for_the_uninterrupted_failure() {
    for source in [
        RefreshSource::Preferences,
        RefreshSource::AccountSelection,
        RefreshSource::AccountView,
    ] {
        let mut notices = RefreshNotices::default();
        let host_failure = HostFailure::AfterRelease("closed".into());
        let mut model = Model {
            connection: Connection::Closed(Err(host_failure.clone())),
            ..Model::default()
        };
        let failure = || Some(Failure::new("unavailable", "settings"));
        model.refresh_failures.update(source, failure());
        let id = active(&model, source).id;
        notices.dismiss(&model, id);
        let mut next = model.clone();
        next.revision += 1;
        next.refresh_failures.update(source, failure());
        notices.reconcile(&next);
        notices.reset_retained();
        assert_eq!(next.refresh_failures, model.refresh_failures);
        assert_eq!(
            notices.select(&next, Page::Settings, SettingsSection::Account, None, &[]),
            vec![RuntimeNotice::Closed(&host_failure)]
        );

        // The observer skipped the recovery in between two identical failures.
        next.refresh_failures.update(source, None);
        next.refresh_failures.update(source, failure());
        notices.reconcile(&next);
        notices.dismiss(&next, id);
        let current = active(&next, source);
        assert_eq!(
            notices.select(&next, Page::Share, SettingsSection::Account, None, &[]),
            vec![
                RuntimeNotice::Closed(&host_failure),
                RuntimeNotice::Refresh(source, current)
            ]
        );
        notices.dismiss(&next, current.id);
        next.refresh_failures
            .update(source, Some(Failure::new("other", "new reason")));
        notices.reconcile(&next);
        assert!(notices.hidden.is_empty());
    }
}

#[test]
fn one_dismissal_follows_a_shared_diagnostic_across_observer_batches() {
    for observe_overlap in [true, false] {
        let mut notices = RefreshNotices::default();
        let mut model = Model::default();
        let config = empty_env_config();
        let preferences = failure_with(config.clone());
        let mut selection = failure_with(config);
        selection.code = "request_rejected".into();
        model
            .refresh_failures
            .update(RefreshSource::Preferences, Some(preferences.clone()));
        model.refresh_failures.update(
            RefreshSource::AccountView,
            Some(Failure::new("unavailable", "account view")),
        );
        model
            .refresh_failures
            .update(RefreshSource::RetainedRequest, Some(preferences));
        notices.dismiss(&model, active(&model, RefreshSource::Preferences).id);
        model
            .refresh_failures
            .update(RefreshSource::AccountSelection, Some(selection));
        if observe_overlap {
            notices.reconcile(&model);
        }
        model
            .refresh_failures
            .update(RefreshSource::Preferences, None);
        notices.reconcile(&model);
        let selected = |page| notices.select(&model, page, SettingsSection::Account, None, &[]);
        let view = RefreshSource::AccountView;
        let request = RefreshSource::RetainedRequest;
        assert_eq!(
            selected(Page::Share),
            vec![RuntimeNotice::Refresh(view, active(&model, view))]
        );
        assert_eq!(
            selected(Page::Transfers),
            vec![RuntimeNotice::Refresh(request, active(&model, request))]
        );
    }
}

#[test]
fn a_hidden_scan_keeps_one_recovery_action_on_transfers() {
    let mut notices = RefreshNotices::default();
    let mut model = Model::default();
    model.refresh_failures.update(
        RefreshSource::RetainedScan,
        Some(Failure::new("retained_scan_failed", "scan")),
    );
    model.refresh_failures.update(
        RefreshSource::RetainedRequest,
        Some(Failure::new("unavailable", "request")),
    );
    for source in [RefreshSource::RetainedRequest, RefreshSource::RetainedScan] {
        notices.reconcile(&model);
        let failure = active(&model, source);
        let projected = |notices: &RefreshNotices, page| {
            notices.select(&model, page, SettingsSection::General, None, &[])
        };
        assert_eq!(
            projected(&notices, Page::Transfers),
            vec![RuntimeNotice::Refresh(source, failure)]
        );
        notices.dismiss(&model, failure.id);
        assert_eq!(
            projected(&notices, Page::Transfers),
            vec![RuntimeNotice::RecheckDownloads]
        );
        assert_eq!(projected(&notices, Page::Receive), Vec::new());
        notices.reset_retained();
        assert_eq!(
            projected(&notices, Page::Receive),
            vec![RuntimeNotice::Refresh(source, failure)]
        );
        model.refresh_failures.update(source, None);
    }
    notices.reconcile(&model);
    assert_eq!(
        notices.select(&model, Page::Transfers, SettingsSection::General, None, &[]),
        Vec::new()
    );
}
