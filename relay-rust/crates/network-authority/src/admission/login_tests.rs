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
fn account_reserve_allows_a_typo_and_correction_despite_repeated_failures() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    let (id, secret) = seed_password_account(&mut authority, 1, "alice", &correct);

    for _ in 0..7 {
        assert_credentials(authority.login("repeat", " ALICE ", &wrong));
    }
    for _ in 0..3 {
        let before = authority.store.put_count;
        assert_wait(authority.login("repeat", "alice", &correct), 60);
        assert_eq!(authority.store.put_count, before);
        authority.environment.now += 60;
        assert_credentials(authority.login("repeat", "alice", &wrong));
    }
    assert_credentials(authority.login("laptop", "alice", &wrong));
    let session = authority.login("laptop", "alice", &correct).unwrap();
    assert_eq!(session.account, id);
    assert_eq!(authority.refresh(&secret).unwrap().account, id);
    // Independent success cannot reset someone else's failure history.
    assert_wait(authority.login("repeat", "alice", &wrong), 120);
}

#[test]
fn distributed_failures_remain_bounded_across_rollover_without_charging_denials() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    authority.environment.now = (authority.environment.now / DAY_SECONDS + 1) * DAY_SECONDS - 1;
    let (_, secret) = seed_password_account(&mut authority, 1, "alice", &correct);
    seed_password_account(&mut authority, 2, "bob", &correct);
    for i in 0..10 {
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
fn administrator_failure_policy_is_independent_of_the_entered_name() {
    let mut authority = fixture();
    let correct = test_verifier("correct");
    let wrong = test_verifier("incorrect");
    authority
        .initialize_admin("init", "init", "admin", &correct)
        .unwrap();

    // Both failure modes compete for the same ordinary capacity.
    for _ in 0..10 {
        assert_credentials(authority.admin_login("first", "admin", &wrong));
        assert_credentials(authority.admin_login("second", "other", &correct));
    }
    for name in ["admin", "other"] {
        assert_credentials(authority.admin_login("third", name, &wrong));
    }
    let before = authority.store.put_count;
    for name in ["admin", "other"] {
        assert_wait(authority.admin_login("third", name, &wrong), 6);
    }
    assert_eq!(authority.store.put_count, before);

    let session = authority
        .admin_login("operator", " ADMIN ", &correct)
        .unwrap();
    authority.require_admin(&session).unwrap();
    for i in 0..8 {
        assert_credentials(authority.admin_login(&format!("new{i}"), "other", &wrong));
    }
    for name in ["admin", "other"] {
        assert_wait(authority.admin_login("fresh", name, &wrong), 2);
    }
    authority.require_admin(&session).unwrap();
    authority.environment.now += 2;
    authority
        .admin_login("operator", "admin", &correct)
        .unwrap();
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
