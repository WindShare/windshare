use super::super::metered_tests::next_billing_period;
use super::*;
use crate::{
    Database, Endpoint,
    node::{Identity, MonthlyBudget},
    test_support::capture_events,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use rusqlite::Connection;
use tempfile::TempDir;
use tokio::time::advance;
use windshare_relay_access::trust::Generation;
use windshare_relay_core::identifiers::ShareId;

const OLD_CAPACITY: u64 = 10_000_000;
const NEW_CAPACITY: u64 = 2_000_000;
const QUOTA: usize = 128;

fn load_fields(node: &Runtime) -> serde_json::Value {
    let events = capture_events(|| node.log_load_summary());
    let fields = &events[0]["fields"];
    assert_eq!(fields["event"], "node_load_summary");
    fields.clone()
}

#[tokio::test(start_paused = true)]
async fn load_log_includes_exact_minute_cutoffs_for_first_and_repeat_visits() {
    let node = Runtime::default();
    let registrations = node.metrics.registrations();
    let share = ShareId::new([1; 12]).unwrap();
    let tick = Duration::from_millis(1);
    registrations.publish(share);
    advance(Duration::from_mins(6).checked_sub(tick).unwrap()).await;
    let early = load_fields(&node);
    assert_eq!(early["idle_registrations"], 1);
    assert_eq!(early["idle_registrations_ge_6m"], 0);
    advance(tick).await;
    let six = load_fields(&node);
    assert_eq!(six["idle_registrations_ge_6m"], 1);
    assert_eq!(six["idle_registrations_ge_10m"], 0);
    registrations.activate(share);
    registrations.last_session_ended(share);

    advance(Duration::from_mins(10).checked_sub(tick).unwrap()).await;
    assert_eq!(load_fields(&node)["idle_registrations_ge_10m"], 0);
    advance(tick).await;
    let ten = load_fields(&node);
    assert_eq!(ten["idle_registrations_ge_6m"], 1);
    assert_eq!(ten["idle_registrations_ge_10m"], 1);
    assert_eq!(ten["idle_registrations_ge_1h"], 0);
    registrations.activate(share);

    // Distinct counts make a swapped or duplicated log field observable.
    registrations.last_session_ended(share);
    advance(Duration::from_mins(6)).await;
    registrations.activate(share);
    registrations.last_session_ended(share);
    registrations.activate(share);
    let active = load_fields(&node);
    assert_eq!(active["idle_registrations"], 0);
    assert_eq!(active["first_activations_total"], 1);
    assert_eq!(active["first_activations_after_6m_total"], 1);
    assert_eq!(active["first_activations_after_10m_total"], 0);
    assert_eq!(active["repeat_activations_total"], 3);
    assert_eq!(active["repeat_activations_after_6m_total"], 2);
    assert_eq!(active["repeat_activations_after_10m_total"], 1);
    assert_eq!(active["repeat_activations_after_1h_total"], 0);
}

#[tokio::test(start_paused = true)]
async fn load_log_distinguishes_live_idle_counts_from_cumulative_confirmations() {
    let node = Runtime::default();
    let registrations = node.metrics.registrations();
    let new = ShareId::new([1; 12]).unwrap();
    let returning = ShareId::new([2; 12]).unwrap();
    registrations.publish(new);
    registrations.publish(returning);
    registrations.activate(returning);
    registrations.last_session_ended(returning);

    advance(Duration::from_hours(72)).await;
    let weekend = load_fields(&node);
    assert_eq!(weekend["published_registrations"], 2);
    assert_eq!(weekend["idle_registrations_ge_72h"], 2);
    assert_eq!(weekend["idle_registrations_ge_96h"], 0);
    registrations.activate(returning);
    advance(Duration::from_hours(24)).await;
    assert_eq!(load_fields(&node)["idle_registrations_ge_96h"], 1);
    registrations.activate(new);
    registrations.remove(new);
    registrations.remove(returning);
    for _ in 0..2 {
        let after = load_fields(&node);
        assert_eq!(after["published_registrations"], 0);
        assert_eq!(after["idle_registrations_ge_1h"], 0);
        assert_eq!(after["first_activations_total"], 2);
        assert_eq!(after["first_activations_after_6m_total"], 1);
        assert_eq!(after["first_activations_after_10m_total"], 1);
        assert_eq!(after["first_activations_after_96h_total"], 1);
        assert_eq!(after["repeat_activations_total"], 1);
        assert_eq!(after["repeat_activations_after_72h_total"], 1);
        assert_eq!(after["repeat_activations_after_96h_total"], 0);
    }
}

fn configured_node() -> (TempDir, Endpoint, Runtime, Settings) {
    let directory = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&directory.path().join("node.sqlite"), endpoint.identity).unwrap();
    let settings = Settings {
        ceiling: crate::node::Ceiling {
            bytes_per_second: Some(OLD_CAPACITY),
            ..Default::default()
        },
        relay_budget: Some(MonthlyBudget {
            bytes: QUOTA as u64,
            reset_day_utc: 1,
        }),
        ..Settings::default()
    };
    let node = Runtime::default();
    node.identify(Identity::generate().unwrap()).unwrap();
    node.install_settings(settings.clone(), store).unwrap();
    (directory, endpoint, node, settings)
}

fn describe(node: &Runtime, endpoint: &Endpoint) -> serde_json::Value {
    let body: serde_json::Value =
        serde_json::from_slice(&node.descriptor(endpoint).unwrap()).unwrap();
    let payload = URL_SAFE_NO_PAD
        .decode(body["descriptor"].as_str().unwrap())
        .unwrap();
    serde_json::from_slice(&payload).unwrap()
}

fn assert_public_settings(node: &Runtime, endpoint: &Endpoint, capacity: u64, anonymous: bool) {
    assert_eq!(node.governor.capacity(), Some(capacity));
    assert_eq!(
        node.access
            .public_access(now().unsigned_abs())
            .unwrap()
            .anonymous,
        anonymous
    );
    let descriptor = describe(node, endpoint);
    assert_eq!(descriptor["public_capacity_bytes_per_second"], capacity);
    if node.available() {
        assert_eq!(descriptor["public_relay"]["anonymous"], anonymous);
    } else {
        assert_eq!(descriptor["public_relay"]["state"], "budget_exhausted");
    }
}

fn change_public_settings(settings: &mut Settings) {
    settings.ceiling.bytes_per_second = Some(NEW_CAPACITY);
    settings.access.anonymous = false;
}

fn write_bytes(node: &Runtime, bytes: usize) -> std::io::Result<usize> {
    use crate::node::{WriteOrigin, budget::WriteAttempt};
    use std::task::Poll;
    let origin = WriteOrigin::test_public();
    node.refill_budgets(&origin, bytes as u64, now()).unwrap();
    let WriteAttempt::Socket(Poll::Ready(written)) =
        node.write_egress(node.epoch(), &origin, bytes, now(), |length| {
            Poll::Ready(Ok(length))
        })?
    else {
        panic!("funded writer did not complete");
    };
    written
}

fn exhaust_budget(node: &Runtime) {
    assert_eq!(write_bytes(node, QUOTA).unwrap(), QUOTA);
    assert!(write_bytes(node, 1).is_err());
    assert!(!node.available());
}

#[test]
fn rejected_reset_day_keeps_live_settings_and_descriptor() {
    let (_directory, endpoint, node, mut settings) = configured_node();
    let changes = node.access.changes();
    assert_eq!(write_bytes(&node, QUOTA - 1).unwrap(), QUOTA - 1);
    change_public_settings(&mut settings);
    settings.relay_budget.as_mut().unwrap().reset_day_utc = 15;

    let error = node.update(settings, now()).unwrap_err();
    assert!(
        error
            .to_string()
            .contains("billing reset day cannot change")
    );
    assert_public_settings(&node, &endpoint, OLD_CAPACITY, true);
    assert!(!changes.has_changed().unwrap());
    assert_eq!(write_bytes(&node, 1).unwrap(), 1);
}

#[test]
fn issuer_write_failure_rolls_back_the_pending_billing_period() {
    let (directory, endpoint, node, mut settings) = configured_node();
    exhaust_budget(&node);
    let changes = node.access.changes();
    let store = node.state.lock().unwrap().control.clone().unwrap();
    let previous_budget = store.load_budgets().unwrap().monthly.unwrap();

    let db = Connection::open(directory.path().join("node.sqlite")).unwrap();
    db.execute_batch(
        "CREATE TRIGGER reject_issuer BEFORE INSERT ON access_authorities
           BEGIN SELECT RAISE(ABORT, 'injected issuer write failure'); END;",
    )
    .unwrap();
    change_public_settings(&mut settings);
    let root = SigningKey::from_bytes(&[7; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number: 1,
        key: SigningKey::from_bytes(&[8; 32]).verifying_key().to_bytes(),
        not_before: 1,
        expires_at: 2,
    };
    settings
        .access
        .trusted_issuers
        .push(super::super::access::TrustedIssuer {
            root: URL_SAFE_NO_PAD.encode(generation.issuer),
            certificate: URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap()),
        });

    let effective_at = next_billing_period(&node);
    let error = node.update(settings.clone(), effective_at).unwrap_err();
    assert!(format!("{error:#}").contains("injected issuer write failure"));
    let stored_budget = store.load_budgets().unwrap().monthly.unwrap();
    assert_eq!(stored_budget.period, previous_budget.period);
    assert_eq!(stored_budget.reserved, previous_budget.reserved);
    assert_public_settings(&node, &endpoint, OLD_CAPACITY, true);
    assert!(!node.available());
    assert!(!changes.has_changed().unwrap());

    db.execute_batch("DROP TRIGGER reject_issuer;").unwrap();
    node.update(settings, effective_at).unwrap();
    assert_eq!(
        store.load_budgets().unwrap().monthly.unwrap().period,
        effective_at
    );
    assert_public_settings(&node, &endpoint, NEW_CAPACITY, false);
    assert!(node.available());
    assert!(changes.has_changed().unwrap());
    assert_eq!(write_bytes(&node, QUOTA).unwrap(), QUOTA);
}

#[test]
fn rejected_file_allows_the_active_budget_to_roll_over() {
    let (directory, endpoint, node, mut settings) = configured_node();
    exhaust_budget(&node);
    change_public_settings(&mut settings);
    settings.relay_budget.as_mut().unwrap().reset_day_utc = 15;
    let path = directory.path().join("settings.json");
    std::fs::write(
        &path,
        serde_json::to_vec(&serde_json::json!({
            "listen": "127.0.0.1:8484",
            "database": "node.sqlite",
            "identity_file": "identity",
            "node": settings,
        }))
        .unwrap(),
    )
    .unwrap();

    assert!(
        node.refresh_settings(Some(&path), next_billing_period(&node))
            .is_err()
    );
    assert_public_settings(&node, &endpoint, OLD_CAPACITY, true);
    assert!(node.available());
    assert_eq!(write_bytes(&node, QUOTA).unwrap(), QUOTA);
}

#[test]
fn unchanged_config_file_skips_reapplying_while_still_rolling_over_budgets() {
    let (directory, endpoint, node, settings) = configured_node();
    exhaust_budget(&node);
    let path = directory.path().join("settings.json");
    std::fs::write(
        &path,
        serde_json::to_vec(&serde_json::json!({
            "listen": "127.0.0.1:8484",
            "database": "node.sqlite",
            "identity_file": "identity",
            "node": settings,
        }))
        .unwrap(),
    )
    .unwrap();

    let current = now();
    node.refresh_settings(Some(&path), current).unwrap();
    let changes = node.access.changes();
    node.refresh_settings(Some(&path), current).unwrap();
    assert!(!changes.has_changed().unwrap());
    assert!(!node.available());

    // Crossing the billing period rolls over active budgets without re-applying unchanged settings.
    node.refresh_settings(Some(&path), next_billing_period(&node))
        .unwrap();
    assert!(!changes.has_changed().unwrap());
    assert_public_settings(&node, &endpoint, OLD_CAPACITY, true);
    assert!(node.available());
    assert_eq!(write_bytes(&node, QUOTA).unwrap(), QUOTA);
}

#[test]
fn spent_public_day_changes_discovery_without_revoking_the_node() {
    let (_directory, endpoint, node, mut settings) = configured_node();
    settings.contribution.daily_bytes = Some(1);
    let today = now();
    node.update(settings.clone(), today).unwrap();
    let connection_epoch = node.epoch();
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "enabled"
    );
    assert_eq!(write_bytes(&node, 1).unwrap(), 1);
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "budget_exhausted"
    );
    assert!(node.available());
    node.update(settings, today + chrono::TimeDelta::days(1).num_seconds())
        .unwrap();
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "enabled"
    );
    assert_eq!(node.epoch(), connection_epoch);
}

fn capture_pacing_warnings(exercise: impl FnOnce()) -> Vec<serde_json::Value> {
    capture_events(exercise)
        .into_iter()
        .filter(|entry| entry["fields"]["event"] == "relay_pacing_disabled")
        .collect()
}

#[test]
fn unpaced_relay_warns_once_per_transition_including_default_startup() {
    const NO_WARNINGS: &[serde_json::Value] = &[];
    let directory = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&directory.path().join("node.sqlite"), endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let expected_node_id = identity.id();
    let node = Runtime::default();
    node.identify(identity).unwrap();

    let mut settings = Settings {
        services: super::super::Services {
            relay: false,
            stun: true,
        },
        ..Settings::default()
    };
    let warnings = capture_pacing_warnings(|| {
        node.install_settings(settings.clone(), store).unwrap();
    });
    assert_eq!(warnings, NO_WARNINGS);

    settings.services.relay = true;
    let warnings = capture_pacing_warnings(|| {
        node.update(settings.clone(), now()).unwrap();
        node.update(settings.clone(), now()).unwrap();
    });
    assert_eq!(warnings.len(), 1);
    assert_eq!(warnings[0]["fields"]["node_id"], expected_node_id);
    assert_eq!(warnings[0]["fields"]["zone"], "global");

    settings.ceiling.bytes_per_second = Some(OLD_CAPACITY);
    let warnings = capture_pacing_warnings(|| {
        node.update(settings.clone(), now()).unwrap();
    });
    assert_eq!(warnings, NO_WARNINGS);

    let invalid = Settings {
        ceiling: crate::node::Ceiling::default(),
        relay_budget: Some(MonthlyBudget {
            bytes: QUOTA as u64,
            reset_day_utc: 0,
        }),
        ..settings.clone()
    };
    let warnings = capture_pacing_warnings(|| {
        assert!(node.update(invalid, now()).is_err());
    });
    assert_eq!(warnings, NO_WARNINGS);

    // Public contribution pacing alone still governs non-owner traffic.
    settings.ceiling.bytes_per_second = None;
    settings.contribution.bytes_per_second = Some(NEW_CAPACITY);
    let warnings = capture_pacing_warnings(|| {
        node.update(settings.clone(), now()).unwrap();
    });
    assert_eq!(warnings, NO_WARNINGS);

    settings.contribution.bytes_per_second = None;
    let warnings = capture_pacing_warnings(|| {
        node.update(settings.clone(), now()).unwrap();
    });
    assert_eq!(warnings.len(), 1);

    let default_store =
        Database::open(&directory.path().join("default.sqlite"), endpoint.identity).unwrap();
    let default_node = Runtime::default();
    let warnings = capture_pacing_warnings(|| {
        default_node
            .install_settings(Settings::default(), default_store)
            .unwrap();
    });
    assert_eq!(warnings.len(), 1);
}
#[test]
fn headless_contribution_is_durable_and_independent_of_the_host_uplink() {
    use crate::node::{Ceiling, contribution::Policy};
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("node.sqlite");
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let settings = Settings {
        ceiling: Ceiling {
            connections: Some(3),
            ..Default::default()
        },
        ..Settings::default()
    };
    let open = || {
        let node = Runtime::default();
        node.identify(Identity::generate().unwrap()).unwrap();
        node.configure(
            settings.clone(),
            Database::open(&path, endpoint.identity).unwrap(),
        )
        .unwrap();
        node
    };
    let node = open();
    let policy = Policy {
        enabled: false,
        host_uplink: Some(25_000_000),
        bytes_per_second: Some(2_000_000),
        ..Policy::default()
    };
    let changes = node.access.changes();
    node.set_contribution(policy, now()).unwrap();
    assert!(changes.has_changed().unwrap());
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "disabled"
    );
    node.set_contribution(policy, now()).unwrap();
    drop(node);
    let node = open();
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "disabled"
    );
    assert!(describe(&node, &endpoint)["public_capacity_bytes_per_second"].is_null());
    assert_eq!(node.access.public_connections(), 3);
    {
        let state = node.state.lock().unwrap();
        assert_eq!(state.settings.contribution.daily_bytes, None);
        assert_eq!(state.settings.contribution.bytes_per_second, None);
        assert_eq!(state.settings.host_uplink, None);
    }
    node.set_contribution(
        Policy {
            enabled: true,
            daily_bytes: Some(0),
            ..policy
        },
        now(),
    )
    .unwrap();
    assert_eq!(
        describe(&node, &endpoint)["public_capacity_bytes_per_second"],
        2_000_000
    );
    assert_eq!(
        describe(&node, &endpoint)["public_relay"]["state"],
        "budget_exhausted"
    );
}

#[test]
fn contribution_updates_apply_synchronously_even_when_config_file_is_broken() {
    use crate::node::{Ceiling, contribution::Policy};
    let dir = tempfile::tempdir().unwrap();
    let db_path = dir.path().join("node.sqlite");
    let config_path = dir.path().join("node.json");
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let initial = Settings {
        ceiling: Ceiling {
            bytes_per_second: Some(5_000_000),
            connections: Some(8),
            ..Default::default()
        },
        relay_budget: Some(MonthlyBudget {
            bytes: QUOTA as u64,
            reset_day_utc: 1,
        }),
        ..Settings::default()
    };
    let node = Runtime::default();
    node.identify(Identity::generate().unwrap()).unwrap();
    node.configure(
        initial.clone(),
        Database::open(&db_path, endpoint.identity).unwrap(),
    )
    .unwrap();

    // Corrupt node.json before saving contribution limits: console updates must still apply.
    std::fs::write(&config_path, b"{not valid json").unwrap();
    assert!(node.refresh_settings(Some(&config_path), now()).is_err());

    let updated = Policy {
        enabled: false,
        daily_bytes: Some(4_096),
        bytes_per_second: Some(10_000_000),
        connections: 32,
        host_uplink: Some(25_000_000),
    };
    node.set_contribution(updated, now()).unwrap();
    let descriptor = describe(&node, &endpoint);
    assert_eq!(descriptor["public_relay"]["state"], "disabled");
    assert_eq!(descriptor["public_capacity_bytes_per_second"], 5_000_000);
    assert_eq!(node.access.public_connections(), 8);

    // A rejected node.json reload must not overwrite the ceiling reported to the console.
    let mut rejected = initial.clone();
    rejected.ceiling.connections = Some(2);
    rejected.relay_budget.as_mut().unwrap().reset_day_utc = 15;
    std::fs::write(
        &config_path,
        serde_json::to_vec(&serde_json::json!({
            "listen": "127.0.0.1:8484",
            "database": "node.sqlite",
            "identity_file": "identity",
            "node": rejected,
        }))
        .unwrap(),
    )
    .unwrap();
    assert!(node.refresh_settings(Some(&config_path), now()).is_err());
    assert_eq!(
        node.contribution_view().unwrap()["ceiling"]["connections"],
        8
    );

    // Once node.json recovers with a tighter ceiling, the saved contribution policy survives.
    let mut recovered = initial;
    recovered.ceiling.bytes_per_second = Some(1_500_000);
    recovered.ceiling.connections = Some(4);
    std::fs::write(
        &config_path,
        serde_json::to_vec(&serde_json::json!({
            "listen": "127.0.0.1:8484",
            "database": "node.sqlite",
            "identity_file": "identity",
            "node": recovered,
        }))
        .unwrap(),
    )
    .unwrap();
    node.refresh_settings(Some(&config_path), now()).unwrap();
    let descriptor = describe(&node, &endpoint);
    assert_eq!(descriptor["public_relay"]["state"], "disabled");
    assert_eq!(descriptor["public_capacity_bytes_per_second"], 1_500_000);
    assert_eq!(node.access.public_connections(), 4);
    assert_eq!(
        node.contribution_view().unwrap()["ceiling"]["connections"],
        4
    );
}

#[test]
fn disabling_contribution_clears_community_caps_when_no_static_ceiling_is_configured() {
    use crate::node::contribution::Policy;
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let node = Runtime::default();
    node.configure(Settings::default(), store).unwrap();
    assert!(node.access.public_connections() < usize::MAX);
    assert!(node.has_owner_relay_priority());
    node.set_contribution(
        Policy {
            enabled: false,
            daily_bytes: Some(0),
            bytes_per_second: Some(1_000_000),
            connections: 4,
            host_uplink: Some(10_000_000),
        },
        now(),
    )
    .unwrap();
    assert_eq!(node.access.public_connections(), usize::MAX);
    assert!(!node.has_owner_relay_priority());
    let state = node.state.lock().unwrap();
    assert_eq!(state.settings.contribution.daily_bytes, None);
    assert_eq!(state.settings.contribution.bytes_per_second, None);
    assert_eq!(state.settings.host_uplink, None);
    assert!(!state.settings.access.contributing);
    drop(state);
}

#[test]
fn bootstrap_nodes_hot_reload_updates_subscribers_and_rejects_reserved_suffixes() {
    let dir = tempfile::tempdir().unwrap();
    let db_path = dir.path().join("node.sqlite");
    let config_path = dir.path().join("node.json");
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();

    let mut settings = Settings {
        bootstrap_nodes: vec!["https://seed1.example".into()],
        ..Settings::default()
    };
    let node = Runtime::default();
    node.identify(Identity::generate().unwrap()).unwrap();
    node.configure(
        settings.clone(),
        Database::open(&db_path, endpoint.identity).unwrap(),
    )
    .unwrap();

    let mut seeds_watch = node.subscribe_bootstrap_nodes();
    assert_eq!(
        seeds_watch.borrow_and_update().as_ref(),
        ["https://seed1.example"]
    );

    let write_config = |node_settings: &Settings| {
        std::fs::write(
            &config_path,
            serde_json::to_vec(&serde_json::json!({
                "listen": "127.0.0.1:8484",
                "database": "node.sqlite",
                "identity_file": "identity",
                "node": node_settings,
            }))
            .unwrap(),
        )
        .unwrap();
    };

    // Unrelated node edits must not wake bootstrap_nodes subscribers.
    settings.region = "us-west".into();
    write_config(&settings);
    node.refresh_settings(Some(&config_path), now()).unwrap();
    assert!(!seeds_watch.has_changed().unwrap());

    // Valid bootstrap_nodes updates notify subscribers and update Runtime::bootstrap_nodes.
    settings
        .bootstrap_nodes
        .push("https://seed2.example".into());
    write_config(&settings);
    node.refresh_settings(Some(&config_path), now()).unwrap();
    assert!(seeds_watch.has_changed().unwrap());
    assert_eq!(
        seeds_watch.borrow_and_update().as_ref(),
        ["https://seed1.example", "https://seed2.example"]
    );

    // Reserved DNS suffix seeds fail reload without disturbing active seeds.
    let mut invalid = settings;
    invalid.bootstrap_nodes = vec!["https://seed.local".into()];
    write_config(&invalid);
    assert!(node.refresh_settings(Some(&config_path), now()).is_err());
    assert!(!seeds_watch.has_changed().unwrap());
    assert_eq!(
        seeds_watch.borrow().as_ref(),
        ["https://seed1.example", "https://seed2.example"]
    );
}

#[test]
fn default_self_hosted_contribution_tracks_monthly_budget_without_pacing_warning() {
    use crate::node::contribution::Policy;
    const TWENTY_GIB: u64 = 20 * 1024 * 1024 * 1024;
    const NO_WARNINGS: &[serde_json::Value] = &[];

    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://community.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let node = Runtime::default();
    node.identify(Identity::generate().unwrap()).unwrap();

    // Unbudgeted self-hosted startup defaults to 20 GiB/day, unlimited bandwidth,
    // adaptive preemption, and no spurious unpaced-relay warning.
    let warnings = capture_pacing_warnings(|| {
        node.configure(Settings::default(), store).unwrap();
    });
    assert_eq!(warnings, NO_WARNINGS);
    assert_eq!(node.governor.preemption_mode(), "adaptive");
    assert!(describe(&node, &endpoint)["public_capacity_bytes_per_second"].is_null());
    assert_eq!(
        node.contribution_view().unwrap()["defaults"]["daily_bytes"],
        TWENTY_GIB
    );
    {
        let state = node.state.lock().unwrap();
        assert_eq!(state.settings.contribution.daily_bytes, Some(TWENTY_GIB));
        assert_eq!(state.settings.contribution.bytes_per_second, None);
    }

    // Adding a monthly relay_budget automatically derives daily public budget as relay_budget / 60.
    let monthly = MonthlyBudget {
        bytes: 1_200_000_000_000,
        reset_day_utc: 1,
    };
    let budgeted = Settings {
        relay_budget: Some(monthly),
        ..Settings::default()
    };
    node.update(budgeted.clone(), now()).unwrap();
    assert_eq!(
        node.contribution_view().unwrap()["defaults"]["daily_bytes"],
        monthly.bytes / 60
    );
    assert_eq!(
        node.state.lock().unwrap().settings.contribution.daily_bytes,
        Some(monthly.bytes / 60)
    );

    // An explicit daily override takes precedence over the monthly-budget default,
    // and clearing it back to None resumes tracking relay_budget / 60.
    node.set_contribution(
        Policy {
            daily_bytes: Some(5_000_000),
            ..Policy::default()
        },
        now(),
    )
    .unwrap();
    assert_eq!(
        node.state.lock().unwrap().settings.contribution.daily_bytes,
        Some(5_000_000)
    );
    node.set_contribution(Policy::default(), now()).unwrap();
    assert_eq!(
        node.state.lock().unwrap().settings.contribution.daily_bytes,
        Some(monthly.bytes / 60)
    );
    assert_eq!(budgeted.relay_budget, Some(monthly));
}

#[test]
fn capped_authority_and_non_contributing_nodes_keep_preemption_disabled() {
    use crate::node::{Ceiling, access::TrustedIssuer, contribution::Policy, usage::Authority};

    // Self-hosted node with a static ceiling disables preemption when contribution turns off.
    let self_hosted_dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(
        &self_hosted_dir.path().join("self-hosted.sqlite"),
        endpoint.identity,
    )
    .unwrap();
    let self_hosted = Runtime::default();
    self_hosted.identify(Identity::generate().unwrap()).unwrap();
    self_hosted
        .configure(
            Settings {
                ceiling: Ceiling {
                    bytes_per_second: Some(5_000_000),
                    ..Default::default()
                },
                ..Settings::default()
            },
            store,
        )
        .unwrap();
    assert_eq!(self_hosted.governor.preemption_mode(), "adaptive");
    assert_eq!(self_hosted.governor.capacity(), Some(5_000_000));

    let events = capture_events(|| {
        self_hosted
            .set_contribution(
                Policy {
                    enabled: false,
                    ..Policy::default()
                },
                now(),
            )
            .unwrap();
    });
    assert_eq!(self_hosted.governor.preemption_mode(), "disabled");
    assert!(self_hosted.has_owner_relay_priority());
    assert_eq!(self_hosted.governor.capacity(), Some(5_000_000));
    let policy_event = events
        .iter()
        .find(|entry| entry["fields"]["event"] == "contribution_policy_changed")
        .expect("contribution_policy_changed event");
    assert_eq!(policy_event["fields"]["previous_enabled"], true);
    assert_eq!(policy_event["fields"]["enabled"], false);
    assert!(policy_event["fields"].get("disabled_notice").is_none());
    let capacity_event = events
        .iter()
        .find(|entry| entry["fields"]["event"] == "governor_capacity_changed")
        .expect("governor_capacity_changed event");
    assert_eq!(capacity_event["fields"]["preemption_mode"], "disabled");

    // Official authority node with a static ceiling never enables preemption.
    let authority_dir = tempfile::tempdir().unwrap();
    let authority_store = Database::open(
        &authority_dir.path().join("authority.sqlite"),
        endpoint.identity,
    )
    .unwrap();
    let root = SigningKey::from_bytes(&[9; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number: 1,
        key: SigningKey::from_bytes(&[10; 32]).verifying_key().to_bytes(),
        not_before: 1,
        expires_at: 2,
    };
    let issuer = URL_SAFE_NO_PAD.encode(generation.issuer);
    let authority_node = Runtime::default();
    authority_node
        .identify(Identity::generate().unwrap())
        .unwrap();
    authority_node
        .configure(
            Settings {
                authority: Some(Authority {
                    url: "https://api.example".into(),
                    issuer: issuer.clone(),
                }),
                ceiling: Ceiling {
                    bytes_per_second: Some(10_000_000),
                    ..Default::default()
                },
                access: super::super::access::Policy {
                    trusted_issuers: vec![TrustedIssuer {
                        root: issuer,
                        certificate: URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap()),
                    }],
                    ..Default::default()
                },
                ..Settings::default()
            },
            authority_store,
        )
        .unwrap();
    assert_eq!(authority_node.governor.preemption_mode(), "disabled");
    assert!(authority_node.has_owner_relay_priority());
    assert_eq!(authority_node.governor.capacity(), Some(10_000_000));
}
