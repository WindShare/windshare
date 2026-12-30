use super::*;
use crate::{
    connection::CapacityTier,
    node::{CapacityDefaults, contribution::Policy},
};
use serde_json::json;

fn read(value: &serde_json::Value) -> (tempfile::TempDir, anyhow::Result<Configuration>) {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.json");
    std::fs::write(&path, serde_json::to_vec(value).unwrap()).unwrap();
    let result = Configuration::read(&path);
    (directory, result)
}
fn fixture() -> serde_json::Value {
    json!({"listen":"127.0.0.1:0","database":"relay.sqlite","identity_file":"identity.json",
        "stun":{"udp_addresses":[],"admin_address":null},
        "node":{"services":{"relay":true,"stun":false}}})
}

#[test]
fn upgrade_uses_the_same_config_relative_ledger_and_public_endpoint_as_startup() {
    let (_directory, result) = read(&fixture());
    let mut config = result.unwrap();
    config.check_upgrade().unwrap();
    let address = "127.0.0.1:8484".parse().unwrap();
    let endpoint = config.public_endpoint(address).unwrap();
    let _host = crate::Database::open(&config.database, endpoint.identity).unwrap();
    assert!(config.check_upgrade().is_err());
    config.listen = address;
    config.check_upgrade().unwrap();
    config.listen.set_port(8485);
    assert!(config.check_upgrade().is_err());
    config.endpoint = Some(endpoint.as_str().to_owned());
    config.check_upgrade().unwrap();
}

fn sized(value: &serde_json::Value, public_connections: usize) -> Result<Configuration> {
    Configuration::decode(Path::new("node.json"), &serde_json::to_vec(value)?, || {
        CapacityDefaults { public_connections }
    })
}

#[test]
fn automatic_pools_admit_the_full_public_split_without_spending_owner_or_standard_reserves() {
    for connections in [64, 128, 256, 512, 1024, 2048, 4096] {
        let mut config = sized(&fixture(), connections).unwrap();
        Policy::default().apply_to(&mut config.node);
        let pools = config.connections;
        let tier = CapacityTier::Anonymous;
        let access = &config.node.access;
        assert_eq!(access.public_connections, connections);
        let receivers = connections.div_ceil(crate::connection::RECEIVER_RESERVE_DIVISOR);
        let senders = connections - receivers;
        assert!(pools.sender_limit(tier) >= senders);
        assert!(pools.receiver_limit(tier) >= receivers);
        assert!(access.share_limit(tier) >= senders);
        assert!(pools.sender_limit(tier) < pools.sender_limit(CapacityTier::Standard));
        assert!(pools.sender_limit(CapacityTier::Standard) < pools.senders);
        assert_eq!(
            pools.senders_per_source,
            ConnectionLimits::default().senders_per_source
        );
    }
}

#[test]
fn explicit_pools_and_contribution_caps_are_independent_even_at_the_old_defaults() {
    let mut value = fixture();
    value["connections"] = json!({"senders": 512, "controls_per_source": 12});
    value["node"]["access"] = json!({"max_resident_shares": 1024});
    value["node"]["ceiling"] = json!({"connections": 700});
    let mut config = sized(&value, 2048).unwrap();
    assert_eq!(config.connections.senders, 512);
    assert_eq!(config.connections.receivers, 1024);
    assert_eq!(config.connections.controls, 128);
    assert_eq!(config.connections.controls_per_source, 12);
    assert_eq!(config.node.access.max_resident_shares, 1024);
    for (override_limit, expected) in [(None, 700), (Some(64), 64), (Some(800), 700)] {
        Policy {
            connections: override_limit,
            ..Policy::default()
        }
        .apply_to(&mut config.node);
        assert_eq!(config.node.access.public_connections, expected);
    }
    config.node.ceiling.connections = None;
    Policy::default().apply_to(&mut config.node);
    assert_eq!(config.node.access.public_connections, 2048);

    value["connections"] = json!({"receivers": 256, "controls": 32});
    value["node"]["access"] = json!({});
    let config = sized(&value, 2048).unwrap();
    assert_eq!(config.connections.senders, 2048);
    assert_eq!(config.connections.receivers, 256);
    assert_eq!(config.connections.controls, 32);
    assert_eq!(config.node.access.max_resident_shares, 4096);
}

#[test]
fn authority_configs_never_consult_self_hosted_resources() {
    use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
    use ed25519_dalek::SigningKey;
    use windshare_relay_access::trust::Generation;

    let root = SigningKey::from_bytes(&[41; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        key: SigningKey::from_bytes(&[42; 32]).verifying_key().to_bytes(),
        number: 1,
        not_before: 1,
        expires_at: 3600,
    };
    let issuer = URL_SAFE_NO_PAD.encode(generation.issuer);
    let mut value = fixture();
    value["node"]["authority"] = json!({"url":"https://api.example", "issuer":issuer});
    value["node"]["access"] = json!({"trusted_issuers":[{
        "root":issuer, "certificate":URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap())
    }]});
    let config = Configuration::decode(
        Path::new("node.json"),
        &serde_json::to_vec(&value).unwrap(),
        || panic!("authority must not probe self-hosted capacity"),
    )
    .unwrap();
    assert_eq!(config.connections.senders, 512);
    assert_eq!(config.node.access.max_resident_shares, 1024);
}

#[test]
fn anonymous_defaults_paths_and_explicit_policy_have_one_configuration_owner() {
    let mut value = fixture();
    value["node"]["zone"] = "cn".into();
    let (directory, config) = read(&value);
    let config = config.unwrap();
    assert_eq!(config.database, directory.path().join("relay.sqlite"));
    assert_eq!(config.identity_file, directory.path().join("identity.json"));
    assert!(config.node.access.anonymous);
    value["node"]["access"] = json!({});
    assert!(read(&value).1.unwrap().node.access.anonymous);
    value["node"]["access"] = json!({"anonymous":false});
    assert!(!read(&value).1.unwrap().node.access.anonymous);
    value["node"]["zone"] = "global".into();
    value["node"].as_object_mut().unwrap().remove("access");
    assert!(read(&value).1.unwrap().node.access.anonymous);
}
#[test]
fn resident_limit_includes_owner_reserve_and_is_independent_of_connection_limits() {
    let mut value = fixture();
    let defaults = sized(&value, 64).unwrap();
    assert_eq!(defaults.node.access.max_resident_shares, 1_024);
    let reserve = defaults.node.access.owner_reserved_shares;
    for invalid in [0, reserve] {
        value["node"]["access"] = json!({"max_resident_shares": invalid});
        assert!(read(&value).1.is_err());
    }
    value["node"]["access"] = json!({"max_resident_shares": 4_096});
    let expanded = sized(&value, 64).unwrap();
    assert_eq!(expanded.node.access.max_resident_shares, 4_096);
    assert_eq!(expanded.connections.senders, defaults.connections.senders);
    value["node"]["access"] = json!({"max_resident_shares": 1, "owner_reserved_shares": 0});
    assert!(read(&value).1.is_ok());
}

#[test]
fn invalid_ingress_configuration_is_rejected_before_startup() {
    let cases = [
        ("listen", json!("0.0.0.0:8484")),
        ("proxy", json!({"peers":[],"header":"CF-Connecting-IP"})),
        ("connections", json!({"business": 256})),
        ("connections", json!({"senders": 0})),
        ("connections", json!({"receivers": 0})),
        ("connections", json!({"senders_per_source": 0})),
        ("connections", json!({"receivers_per_source": 0})),
        (
            "connections",
            json!({"senders": 1, "senders_per_source": 2}),
        ),
        (
            "connections",
            json!({"receivers": 1, "receivers_per_source": 2}),
        ),
        (
            "origins",
            json!({"kind":"allowlist","origins":["https://front.example/path"]}),
        ),
        ("obsolete_flag", json!(true)),
    ];
    for (field, invalid) in cases {
        let mut value = fixture();
        value[field] = invalid;
        assert!(read(&value).1.is_err(), "{field} unexpectedly accepted");
    }
    for invalid_ceiling in [0, 1] {
        let mut value = fixture();
        value["node"]["ceiling"] = json!({"connections": invalid_ceiling});
        assert!(
            read(&value).1.is_err(),
            "ceiling.connections={invalid_ceiling} unexpectedly accepted"
        );
    }
}
#[test]
fn shipped_self_hosted_example_is_valid() {
    let value: serde_json::Value = serde_json::from_str(include_str!(
        "../../../../../deploy/wsrelay/node.example.json"
    ))
    .unwrap();
    assert!(read(&value).1.is_ok());
}

#[test]
fn bootstrap_errors_identify_the_seed_and_cause_without_echoing_the_address() {
    for (seed, reason) in [
        ("https://seed.example ", "whitespace"),
        ("https://user:secret@seed.example", "credentials"),
        ("https://seed.example:", "port"),
        ("https://seed.example/mount/..", "path"),
        ("https://1.1", "IPv4"),
    ] {
        let mut config = fixture();
        config["node"]["bootstrap_nodes"] = json!(["https://first.example", seed]);
        let error = sized(&config, 64).err().expect("invalid seed must fail");
        let diagnostic = format!("{error:#}");
        assert!(
            diagnostic.contains("node.bootstrap_nodes[1]"),
            "{diagnostic}"
        );
        assert!(diagnostic.contains(reason), "{diagnostic}");
        assert!(!diagnostic.contains("secret") && !diagnostic.contains(seed));
    }
}

#[test]
fn invalid_relay_budget_reports_field_specific_validation_errors() {
    let mut bad_day = fixture();
    bad_day["node"]["relay_budget"] = json!({"bytes": 1024, "reset_day_utc": 29});
    assert!(
        read(&bad_day)
            .1
            .err()
            .expect("reset day outside 1..=28 must fail")
            .to_string()
            .contains("billing reset day must be 1..28 UTC")
    );

    let mut oversized = fixture();
    oversized["node"]["relay_budget"] = json!({"bytes": u64::MAX, "reset_day_utc": 1});
    assert!(
        read(&oversized)
            .1
            .err()
            .expect("budget above i64::MAX must fail")
            .to_string()
            .contains("relay budget exceeds storage range")
    );
}
