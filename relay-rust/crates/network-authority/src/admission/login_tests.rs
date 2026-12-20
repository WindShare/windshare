use super::*;

fn assert_credentials<T: std::fmt::Debug>(result: Result<T>) {
    assert!(matches!(
        fault_of(result),
        Fault::Denied { reason } if reason == "credentials"
    ));
}

fn assert_wait<T: std::fmt::Debug>(result: Result<T>, seconds: u64) {
    assert!(matches!(
        fault_of(result),
        Fault::RateLimited { retry_after } if retry_after == seconds
    ));
}

#[test]
fn single_source_failures_preserve_full_burst_and_match_unknown_usernames() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    let (id, _) = seed_password_account(&mut authority, 1, "alice", &correct);

    // Existing and unknown usernames must hit the same single-IP limit on attempt 11
    // so a single source cannot distinguish registered accounts from misses.
    for (source, target) in [("probe-existing", "alice"), ("probe-missing", "missing")] {
        for _ in 0..10 {
            assert_credentials(authority.login(source, target, &wrong));
        }
        let before = authority.store.put_count;
        assert_wait(authority.login(source, target, &wrong), 60);
        assert_eq!(authority.store.put_count, before);
    }

    // A normal caller on a fresh source gets 9 mistakes and still succeeds on try 10.
    for _ in 0..9 {
        assert_credentials(authority.login("home", " ALICE ", &wrong));
    }
    let session = authority.login("home", "alice", &correct).unwrap();
    assert_eq!(session.account, id);
}

#[test]
fn single_attacker_source_cannot_drain_account_headroom_for_another_source() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    let (id, secret) = seed_password_account(&mut authority, 1, "alice", &correct);

    for _ in 0..10 {
        assert_credentials(authority.login("repeat", " ALICE ", &wrong));
    }
    for _ in 0..3 {
        let before = authority.store.put_count;
        assert_wait(authority.login("repeat", "alice", &correct), 60);
        assert_eq!(authority.store.put_count, before);
        authority.environment.now += 60;
        assert_credentials(authority.login("repeat", "alice", &wrong));
    }

    // Even after sustained single-source pressure, another source keeps a full burst,
    // including shared-NAT callers that already had multiple typos.
    for _ in 0..3 {
        assert_credentials(authority.login("office-nat", "alice", &wrong));
    }
    let session = authority.login("office-nat", "alice", &correct).unwrap();
    assert_eq!(session.account, id);
    assert_eq!(authority.refresh(&secret).unwrap().account, id);
    // Independent success cannot reset another source's cooldown.
    assert_wait(authority.login("repeat", "alice", &wrong), 60);
}

#[test]
fn distributed_failures_remain_bounded_across_rollover_without_charging_denials() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    authority.environment.now = (authority.environment.now / DAY_SECONDS + 1) * DAY_SECONDS - 1;
    let (_, secret) = seed_password_account(&mut authority, 1, "alice", &correct);
    seed_password_account(&mut authority, 2, "bob", &correct);
    for i in 0..20 {
        assert_credentials(authority.login(&format!("source{i}"), "alice", &wrong));
    }

    let writes = authority.store.put_count;
    assert_wait(authority.login("new", "alice", &correct), 60);
    authority.environment.now += 1;
    assert_wait(authority.login("new", "alice", &correct), 59);
    assert_eq!(authority.store.put_count, writes);
    authority.refresh(&secret).unwrap();
    authority.login("new", "bob", &correct).unwrap();
    authority.environment.now += 59;
    authority.login("new", "alice", &correct).unwrap();

    // Refilling a single shared failure credit admits correct passwords
    // without spending it on the new session.
    authority.login("another", "alice", &correct).unwrap();
    assert_credentials(authority.login("another", "alice", &wrong));
    assert_wait(authority.login("new", "alice", &correct), 60);
}

#[test]
fn admin_blind_probes_do_not_drain_global_failure_capacity_while_targeted_failures_are_bounded() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    authority
        .initialize_admin("init", "init", "operator", &correct)
        .unwrap();

    // Blind distributed probes with wrong usernames never touch global admin budgets.
    for i in 0..40 {
        assert_credentials(authority.admin_login(&format!("bot{i}"), "admin", &correct));
    }
    assert_eq!(
        authority
            .store
            .scan("throttle/admin-failure-global/", None)
            .unwrap()
            .len(),
        0
    );
    assert_eq!(
        authority
            .store
            .scan("throttle/admin-session-global/", None)
            .unwrap()
            .len(),
        0
    );

    // Known-username failures share the global failure ceiling (30 burst, 2s refill)
    // without locking out an existing session or spending on successful logins.
    for i in 0..3 {
        let source = format!("targeted{i}");
        for _ in 0..10 {
            assert_credentials(authority.admin_login(&source, " OPERATOR ", &wrong));
        }
    }
    let before = authority.store.put_count;
    assert_wait(authority.admin_login("fresh-op", "operator", &correct), 2);
    assert_eq!(authority.store.put_count, before);

    authority.environment.now += 2;
    let first = authority
        .admin_login("fresh-op", "operator", &correct)
        .unwrap();
    authority.require_admin(&first).unwrap();
    // Successful login does not consume the single refilled failure credit.
    let second = authority
        .admin_login("backup-op", "operator", &correct)
        .unwrap();
    authority.require_admin(&second).unwrap();

    assert_credentials(authority.admin_login("backup-op", "operator", &wrong));
    assert_wait(authority.admin_login("fresh-op", "operator", &correct), 2);
    authority.require_admin(&first).unwrap();
}

#[test]
fn exhausted_conflict_budget_hides_ownership_but_allows_password_rotation() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let next = test_verifier("new");
    let (id, secret) = seed_password_account(&mut authority, 1, "alice", &correct);
    seed_password_account(&mut authority, 2, "bob", &correct);
    for i in 0..10 {
        assert!(matches!(
            fault_of(authority.set_password(&format!("ip{i}"), &secret, " BOB ", &next)),
            Fault::Denied { reason } if reason == "username_taken"
        ));
    }
    authority.store.reset_reads();
    for name in ["free", "bob"] {
        assert_wait(authority.set_password("other", &secret, name, &next), 15);
        assert_eq!(authority.store.key_reads(&format!("username/{name}")), 0);
    }
    authority
        .set_password("other", &secret, " Alice ", &next)
        .unwrap();
    assert_eq!(
        authority.login("fresh", "alice", &next).unwrap().account,
        id
    );
    authority.environment.now += 15;
    authority
        .set_password("other", &secret, "free", &next)
        .unwrap();
    assert_eq!(authority.login("fresh", "free", &next).unwrap().account, id);
    assert_credentials(authority.login("fresh", "alice", &next));
}

#[test]
fn username_conflict_source_limit_spans_callers_without_charging_the_owner() {
    let mut authority = fixture();
    let verifier = test_verifier("password");
    let (_, owner) = seed_password_account(&mut authority, 1, "owner", &verifier);
    for i in 2..=4 {
        let (_, secret) = seed_password_account(&mut authority, i, &format!("user{i}"), &verifier);
        for _ in 0..10 {
            assert!(matches!(
                fault_of(authority.set_password("shared", &secret, "owner", &verifier)),
                Fault::Denied { reason } if reason == "username_taken"
            ));
        }
    }
    assert_wait(
        authority.set_password("shared", &owner, "available", &verifier),
        5,
    );
    authority
        .set_password("other", &owner, "available", &verifier)
        .unwrap();
}

#[test]
fn exhausted_password_change_budget_hides_username_ownership_without_spending_conflicts() {
    let mut authority = fixture();
    let initial = test_verifier("initial");
    let next = test_verifier("next");
    let (_, secret) = seed_password_account(&mut authority, 1, "alice", &initial);
    seed_password_account(&mut authority, 2, "bob", &initial);
    // Start from full password-change and conflict budgets.
    authority.environment.now += 60;

    for i in 0..5 {
        authority
            .set_password(&format!("rot-{i}"), &secret, "alice", &next)
            .unwrap();
    }

    authority.store.reset_reads();
    let writes_before = authority.store.put_count;
    for name in ["bob", "free"] {
        assert_wait(authority.set_password("probe", &secret, name, &next), 60);
        assert_eq!(authority.store.key_reads(&format!("username/{name}")), 0);
    }
    assert_eq!(authority.store.put_count, writes_before);

    // Refilling one change slot leaves the full 10-conflict burst intact.
    authority.environment.now += 60;
    for _ in 0..10 {
        assert!(matches!(
            fault_of(authority.set_password("probe", &secret, "bob", &next)),
            Fault::Denied { reason } if reason == "username_taken"
        ));
    }
}
