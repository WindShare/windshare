use super::*;
use serde_json::json;

#[test]
fn public_mail_requires_an_inbox_check_for_the_bound_sender() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let sender = "changed@windshare.test";
    authority.environment.mail_sender = Some(sender);
    let email = SettingsChanges {
        registration: Some(RegistrationPolicy::Email),
        ..SettingsChanges::default()
    };
    let verify = EmailVerification::PublicTest {
        session: admin.clone(),
    };
    let (address, delivery) = authority
        .prepare_email("operator", verify, "tester@gmail.com", &[])
        .unwrap();
    assert_ne!(address, "tester@gmail.com");
    assert_eq!(
        Mailbox::parse(&address).unwrap().canonical(),
        "tester@gmail.com"
    );
    let code = delivery.code().to_owned();
    let challenge = delivery
        .accepted(&mut authority.store, authority.environment.now())
        .unwrap();
    assert_eq!(
        authority
            .update_settings(&admin, &SettingsChanges::default())
            .unwrap()
            .mail,
        MailReadiness::Configured {
            sender: sender.into(),
            verified_at: None,
            delivery: PublicDelivery::NeedsTest,
        }
    );
    assert!(authority.update_settings(&admin, &email).is_err());
    let confirm = |a: &mut Authority<Memory, Clock>, session: &str, answer: &str| {
        a.confirm_public_mail(session, &address, &challenge.id, answer)
    };
    assert!(confirm(&mut authority, "invalid", &code).is_err());
    assert!(confirm(&mut authority, &admin, "wrong").is_err());
    let receipt = confirm(&mut authority, &admin, &code).unwrap();
    assert_eq!(receipt.registration_mode, RegistrationMode::Automatic);
    assert_eq!(
        receipt.mail,
        MailReadiness::Configured {
            sender: sender.into(),
            verified_at: Some(authority.environment.now),
            delivery: PublicDelivery::Ready,
        }
    );
    assert!(confirm(&mut authority, &admin, &code).is_err());
    authority.update_settings(&admin, &email).unwrap();

    authority.environment.mail_sender = None;
    let quota = SettingsChanges {
        daily_bytes: Some(1234),
        ..SettingsChanges::default()
    };
    let policy = authority.update_settings(&admin, &quota).unwrap();
    assert_eq!(policy.settings.daily_bytes, 1234);
    assert_eq!(policy.registration_mode, RegistrationMode::Email);
    assert_eq!(
        policy.mail,
        MailReadiness::Disabled {
            reason: MailDisabled::MissingSender
        }
    );
}

#[test]
fn missing_sender_never_relaxes_the_count_policy_or_prevents_an_explicit_override() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    authority.environment.mail_sender = None;
    save(&mut authority.store, "account-count", &4_000u64).unwrap();
    let change = |registration| SettingsChanges {
        registration: Some(registration),
        ..SettingsChanges::default()
    };
    let snapshot = authority.console(&admin).unwrap();
    assert_eq!(snapshot["registration_mode"], "email");
    assert_eq!(snapshot["mail"]["state"], "disabled");
    let manual = authority
        .update_settings(&admin, &change(RegistrationPolicy::ProofOfWork))
        .unwrap();
    assert_eq!(manual.registration_mode, RegistrationMode::ProofOfWork);
    let by_count = change(RegistrationPolicy::ByAccountCount);
    assert!(authority.update_settings(&admin, &by_count).is_err());
    authority.environment.mail_sender = Some(TEST_SENDER);
    assert_eq!(
        authority
            .update_settings(&admin, &by_count)
            .unwrap()
            .registration_mode,
        RegistrationMode::Email
    );
}

#[test]
fn policy_updates_merge_only_specified_fields() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let initial = authority.settings().unwrap();
    let parse = |body| serde_json::from_value::<SettingsChanges>(body).unwrap();

    let refill_seconds = initial.source_rate.refill_seconds + 1;
    let admission = parse(json!({
        "registration": "proof_of_work",
        "source_rate": { "refill_seconds": refill_seconds },
    }));
    authority.update_settings(&admin, &admission).unwrap();

    let daily_bytes = initial.daily_bytes + 1;
    let quota = parse(json!({ "daily_bytes": daily_bytes }));
    let policy = authority.update_settings(&admin, &quota).unwrap();
    assert_eq!(policy.registration_mode, RegistrationMode::ProofOfWork);
    let after_quota = policy.settings;
    assert_eq!(after_quota.registration, RegistrationPolicy::ProofOfWork);
    assert_eq!(after_quota.daily_bytes, daily_bytes);
    assert_eq!(after_quota.pow_bits, initial.pow_bits);

    let burst = initial.source_rate.burst + 1;
    let rate = parse(json!({ "source_rate": { "burst": burst } }));
    let saved = authority.update_settings(&admin, &rate).unwrap().settings;
    assert_eq!(
        saved,
        Settings {
            source_rate: Rate {
                burst,
                refill_seconds
            },
            ..after_quota
        }
    );

    let invalid = parse(json!({ "daily_bytes": daily_bytes + 1, "global_rate": { "burst": 0 } }));
    let error = authority.update_settings(&admin, &invalid).unwrap_err();
    assert!(matches!(
        error.downcast_ref::<Fault>(),
        Some(Fault::Invalid)
    ));
    assert_eq!(authority.settings().unwrap(), saved);
    assert!(serde_json::from_value::<SettingsChanges>(json!({ "daily_bytes": null })).is_err());
}

#[test]
fn node_policy_versions_survive_same_second_changes_and_disabled_reports() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let node = SigningKey::from_bytes(&[43; 32]);
    let node_key = node.verifying_key().to_bytes();
    let enrolled = authority.seed_node(node_key, Zone::Cn, "cn-test");
    assert!(
        enrolled.admission() == windshare_relay_access::usage::Admission::Accepting
            && !enrolled.anonymous
    );
    assert!(
        serde_json::from_str::<NodePolicyChange>(r#"{"field":"admission","value":"disabled"}"#)
            .is_err()
    );
    let account = authority
        .register("source", registration(1))
        .unwrap()
        .account;
    let bytes = status_batch(&authority, &node, account, 1);
    assert_eq!(status(&mut authority, &bytes).1.version, 1);
    let changed = authority
        .set_node_policy(&admin, &node_key, NodePolicyChange::AnonymousSharing(true))
        .unwrap();
    assert!(
        changed.admission() == windshare_relay_access::usage::Admission::Accepting
            && changed.anonymous
    );
    assert_eq!(changed.version, 2);
    let repeated = authority
        .set_node_policy(&admin, &node_key, NodePolicyChange::AnonymousSharing(true))
        .unwrap();
    assert_eq!(repeated.version, 2);

    let mut disabled_node: Node = load(&authority.store, &key("node", &node_key))
        .unwrap()
        .unwrap();
    disabled_node
        .set_state(crate::fleet::NodeState::Disabled)
        .unwrap();
    save(
        &mut authority.store,
        &key("node", &node_key),
        &disabled_node,
    )
    .unwrap();
    assert!(matches!(
        reply(&mut authority, &bytes),
        ReportResult::Status {
            sync: Some(windshare_relay_access::usage::SyncWatermarks {
                block_version: 0,
                revocation_seq: 0
            }),
            ..
        }
    ));
    let disabled = status(&mut authority, &bytes).1;
    assert_eq!(disabled.version, 3);
    assert_eq!(
        disabled.admission,
        windshare_relay_access::usage::Admission::Disabled
    );
    let toggled_disabled = authority
        .set_node_policy(&admin, &node_key, NodePolicyChange::AnonymousSharing(false))
        .unwrap();
    assert!(
        toggled_disabled.admission() == windshare_relay_access::usage::Admission::Disabled
            && !toggled_disabled.anonymous
            && toggled_disabled.version == 4
    );
    let reported = status(&mut authority, &bytes).1;
    assert_eq!(reported.version, 4);
    assert!(
        reported.admission == windshare_relay_access::usage::Admission::Disabled
            && !reported.anonymous
    );
}

#[test]
fn share_and_account_blocks_advance_version_only_when_membership_changes() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let share = [7; 12];
    let account = [9; 16];
    for (blocked, version) in [(true, 2), (true, 2), (false, 4), (false, 4)] {
        authority
            .block(&admin, Block::Share { id: share, blocked })
            .unwrap();
        authority
            .block(
                &admin,
                Block::Account {
                    id: account,
                    blocked,
                },
            )
            .unwrap();
        let blocks = authority.blocks().unwrap();
        assert_eq!(blocks.version, version);
        assert_eq!(blocks.shares.contains(&share), blocked);
        assert_eq!(blocks.accounts.contains(&account), blocked);
    }
}

#[test]
fn node_details_and_load_remain_reachable_beyond_the_console_page() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    for i in 1..=1001u16 {
        let mut id = [0; 32];
        id[..2].copy_from_slice(&i.to_be_bytes());
        authority.seed_node(id, Zone::Global, "local");
    }

    let snapshot = authority.console(&admin).unwrap();
    let first = &snapshot["node_page"];
    assert_eq!(first["entries"].as_array().unwrap().len(), 1000);
    let cursor: [u8; 32] = URL_SAFE_NO_PAD
        .decode(first["next_cursor"].as_str().unwrap())
        .unwrap()
        .try_into()
        .unwrap();
    let mut last = [0; 32];
    last[0] = 255;
    // Insert a key that sorts after every seeded node's encoded public key.
    authority.seed_node(last, Zone::Cn, "additional");
    let now = authority.environment.now;
    let load = Load {
        relay_budget: None,
        applied_policy_version: 0,
        resident_shares: 0,
        active_sessions: 4,
        wire_bytes: 20,
        forwarded_bytes: 17,
        admission_refusals: 1,
        connections: None,
    };
    save(
        &mut authority.store,
        &key("node-load", &last),
        &NodeHeartbeat {
            created_at: now - 1,
            reported_at: now,
            build: None,
            load: load.clone(),
        },
    )
    .unwrap();

    let next = authority.nodes(&admin, Some(cursor)).unwrap();
    assert_eq!(next.entries.len(), 2);
    assert!(next.next_cursor.is_none());
    let row = next
        .entries
        .iter()
        .find(|entry| entry.node.key == last)
        .unwrap();
    let detail = authority.node_by_key(&admin, &last).unwrap();
    let report = detail.report.unwrap();
    assert_eq!(detail.node.spec.zone, Zone::Cn);
    assert_eq!(report.heartbeat.created_at, now - 1);
    assert_eq!(report.heartbeat.reported_at, now);
    assert_eq!(report.heartbeat.load.forwarded_bytes, load.forwarded_bytes);
    assert_eq!(
        row.report.as_ref().unwrap().heartbeat.reported_at,
        report.heartbeat.reported_at
    );
    assert!(authority.nodes("", None).is_err());
    assert!(authority.node_by_key("", &last).is_err());
    assert!(matches!(
        authority
            .node_by_key(&admin, &[99; 32])
            .err()
            .unwrap()
            .downcast_ref(),
        Some(Fault::NodeNotFound)
    ));
}

#[test]
fn admin_password_change_invalidates_prior_sessions_and_console_exposes_username() {
    let mut authority = fixture();
    let initial = test_verifier("correct horse battery");
    let updated = test_verifier("updated-admin-password");
    let wrong = test_verifier("wrong-admin-password");
    let first = authority
        .initialize_admin("once", "once", "Admin", &initial)
        .unwrap();
    assert_eq!(authority.console(&first).unwrap()["username"], "admin");
    let second = authority.admin_login("source", "admin", &initial).unwrap();
    assert!(
        authority
            .change_admin_password("source", &first, &wrong, &updated)
            .unwrap_err()
            .downcast_ref::<Fault>()
            .is_some_and(
                |fault| matches!(fault, Fault::Denied { reason } if reason == "credentials")
            )
    );
    let replacement = authority
        .change_admin_password("source", &first, &initial, &updated)
        .unwrap();
    assert!(authority.require_admin(&first).is_err());
    assert!(authority.require_admin(&second).is_err());
    authority.require_admin(&replacement).unwrap();
    assert!(authority.admin_login("source", "admin", &initial).is_err());
    let signed_in = authority.admin_login("source", "admin", &updated).unwrap();
    authority.require_admin(&signed_in).unwrap();
}

#[test]
fn milestone_reviews_include_thresholds_and_can_be_dismissed() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    authority
        .update_settings(
            &admin,
            &SettingsChanges {
                registration: Some(RegistrationPolicy::Automatic),
                ..SettingsChanges::default()
            },
        )
        .unwrap();
    save(&mut authority.store, "account-count", &999u64).unwrap();
    authority.register("source-a", registration(1)).unwrap();
    authority.environment.now += 10;
    save(&mut authority.store, "account-count", &3_999u64).unwrap();
    authority.register("source-b", registration(2)).unwrap();

    let reviews: Vec<MilestoneReview> =
        serde_json::from_value(authority.console(&admin).unwrap()["reviews"].clone()).unwrap();
    assert_eq!(reviews.len(), 2);
    assert_eq!(reviews[0].count, 1_000);
    assert_eq!(reviews[1].count, 4_000);
    assert_eq!(reviews[1].reached_at, reviews[0].reached_at + 10);

    let remaining = authority.dismiss_review(&admin, 1_000).unwrap();
    assert_eq!(remaining, vec![reviews[1]]);
    assert_eq!(authority.dismiss_review(&admin, 4_000).unwrap(), Vec::new());
    assert!(authority.dismiss_review(&admin, 0).is_err());
    assert!(authority.dismiss_review("", 1_000).is_err());
}
