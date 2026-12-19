use super::{Model, RefreshSource};
use windshare_host::Failure;

#[test]
fn externally_repaired_settings_are_rechecked_once_when_admission_recovers() {
    use super::should_recheck_preferences;
    use windshare_host::{Operation, OperationState, Share};
    let mut before = Model::default();
    before.refresh_failures.update(
        RefreshSource::Preferences,
        Some(Failure::new("settings_unavailable", "settings")),
    );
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
    live.refresh_failures
        .update(RefreshSource::Preferences, None);
    assert!(!should_recheck_preferences(&current, &live));
}
