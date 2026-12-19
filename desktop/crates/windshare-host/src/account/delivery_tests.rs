use super::{AccountCommand, AccountStatus, EmailCodeDelivery};

#[test]
fn profile_code_belongs_to_the_account_and_delivery_across_sign_ins() {
    let status = |account: &str, credential: &str, challenge: &str| -> AccountStatus {
        serde_json::from_value(serde_json::json!({
            "active": true, "state": "ready", "allowance": "available",
            "selection": "selected", "account": account, "credential": credential,
            "remaining_bytes": 42, "remaining_priority_seconds": 1,
            "pending_email": {"address": "same@example.test", "challenge": {"id": challenge}}
        }))
        .unwrap()
    };
    let original = status("alice", "first", "sent");
    let displayed = EmailCodeDelivery::profile(&original, "alice").unwrap();
    let renewed = status("alice", "second", "sent");
    assert_eq!(
        EmailCodeDelivery::profile(&renewed, "alice").unwrap(),
        displayed
    );

    let resent = status("alice", "second", "resent");
    assert_ne!(
        EmailCodeDelivery::profile(&resent, "alice").unwrap(),
        displayed
    );
    let switched = status("bob", "third", "sent");
    assert!(EmailCodeDelivery::profile(&switched, "alice").is_none());
    assert_ne!(
        EmailCodeDelivery::profile(&switched, "bob").unwrap(),
        displayed
    );
    assert!(matches!(
        displayed.command("typed".into()),
        AccountCommand::ConfirmProfileEmail { account_id, challenge, code }
            if account_id == "alice" && challenge == "sent" && code == "typed"
    ));
}

#[test]
fn registration_submission_keeps_the_displayed_delivery_revision() {
    let status = |revision: u64| -> AccountStatus {
        serde_json::from_value(serde_json::json!({
            "active": true, "state": "email_required", "selection": "signed_out",
            "registration_code_revision": revision,
            "allowance": "stale", "remaining_bytes": 0, "remaining_priority_seconds": 0
        }))
        .unwrap()
    };
    assert!(EmailCodeDelivery::registration(&status(0)).is_none());
    let displayed = EmailCodeDelivery::registration(&status(7)).unwrap();
    assert_ne!(
        EmailCodeDelivery::registration(&status(8)).unwrap(),
        displayed
    );
    assert!(matches!(
        displayed.command("typed".into()),
        AccountCommand::Verify { delivery_revision, code }
            if delivery_revision.get() == 7 && code == "typed"
    ));
}
