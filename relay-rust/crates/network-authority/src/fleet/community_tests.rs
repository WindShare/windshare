use super::*;
use ed25519_dalek::{Signer, SigningKey};
use serde_json::{Value, json};

const NOW: u64 = 1_800_000_000;

fn keypair(seed: u8) -> (SigningKey, String, String) {
    let signing = SigningKey::from_bytes(&[seed; 32]);
    let verifying = signing.verifying_key().to_bytes();
    let node_key = B64.encode(verifying);
    let node_id = B64.encode(
        Sha256::new()
            .chain_update(NODE_IDENTITY_DOMAIN)
            .chain_update(verifying)
            .finalize(),
    );
    (signing, node_key, node_id)
}

fn signed_gossip(
    seed: u8,
    relay_endpoint: &str,
    purpose: Purpose,
    mutate: impl FnOnce(&mut Value),
) -> Value {
    let (signing, node_key, node_id) = keypair(seed);
    let mut payload = json!({
        "version": DESCRIPTOR_VERSION,
        "platform": NODE_PLATFORM_NATIVE,
        "node_id": node_id,
        "node_key": node_key,
        "relay_endpoint": relay_endpoint,
        "services": { "relay": true, "stun": false },
        "public_relay": { "state": "enabled", "anonymous": true },
        "stun": [],
        "zone": "global",
        "region": "jp-tokyo",
        "provider": "volunteer-cloud",
        "operator": "alice",
        "public_capacity_bytes_per_second": 3_125_000u64,
        "issued_at": NOW - 60,
        "expires_at": NOW + 3600,
    });
    mutate(&mut payload);
    let bytes = serde_json::to_vec(&payload).unwrap();
    let sig = signing.sign(&[purpose.domain(), &bytes].concat());
    json!({
        "version": DESCRIPTOR_VERSION,
        "descriptor": B64.encode(bytes),
        "signature": B64.encode(sig.to_bytes()),
    })
}

fn seed_candidate(
    alias: &str,
    relay: &str,
    state: NodeState,
    reporting: bool,
    report_stale: bool,
) -> SeedCandidate {
    SeedCandidate {
        alias: alias.to_owned(),
        relay: relay.to_owned(),
        state,
        reporting,
        report_stale,
    }
}

#[test]
fn select_seeds_ranks_healthy_active_first_and_bounds_count() {
    let mut candidates = vec![
        seed_candidate(
            "off",
            "https://off.example",
            NodeState::Disabled,
            true,
            false,
        ),
        seed_candidate("bad", "http://bad.example", NodeState::Active, true, false),
        seed_candidate(
            "stale-a",
            "https://stale.example",
            NodeState::Active,
            true,
            true,
        ),
        seed_candidate(
            "fresh-d",
            "https://drain.example",
            NodeState::Draining,
            true,
            false,
        ),
        seed_candidate(
            "fresh-c",
            "https://canary.example",
            NodeState::Canary,
            true,
            false,
        ),
        seed_candidate(
            "new-a",
            "https://new.example",
            NodeState::Active,
            false,
            false,
        ),
        seed_candidate(
            "fresh-b",
            "https://b.example",
            NodeState::Active,
            true,
            false,
        ),
        seed_candidate(
            "fresh-a",
            "https://a.example",
            NodeState::Active,
            true,
            false,
        ),
        seed_candidate("dup-a", "https://a.example", NodeState::Active, true, false),
    ];
    for i in 0..10 {
        candidates.push(seed_candidate(
            &format!("extra-{i:02}"),
            &format!("https://extra-{i}.example"),
            NodeState::Active,
            true,
            false,
        ));
    }

    let (selected, total) = select_seeds(&candidates);
    assert_eq!(total, 16);
    assert_eq!(selected.len(), MAX_SEED_QUERIES);
    assert_eq!(selected[0].alias, "extra-00");
    assert!(
        selected
            .iter()
            .all(|s| s.alias != "off" && s.alias != "bad")
    );
    assert!(selected.iter().all(|s| s.alias != "stale-a"));

    let small = vec![
        seed_candidate("stale", "https://s.example", NodeState::Active, true, true),
        seed_candidate(
            "unreported",
            "https://u.example",
            NodeState::Active,
            false,
            false,
        ),
        seed_candidate(
            "draining",
            "https://d.example",
            NodeState::Draining,
            true,
            false,
        ),
        seed_candidate(
            "canary",
            "https://c.example",
            NodeState::Canary,
            true,
            false,
        ),
        seed_candidate(
            "active",
            "https://a.example",
            NodeState::Active,
            true,
            false,
        ),
    ];
    let (ordered, small_total) = select_seeds(&small);
    let aliases: Vec<_> = ordered.iter().map(|s| s.alias.as_str()).collect();
    assert_eq!(small_total, 5);
    assert_eq!(
        aliases,
        vec!["active", "canary", "draining", "unreported", "stale"]
    );
}

#[test]
fn aggregate_merges_observers_keeps_fresher_descriptor_and_ranks_peers() {
    let dns_old = signed_gossip(1, "wss://tokyo.example/v2/ws", Purpose::Gossip, |p| {
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:tokyo.example:3478"]);
        p["public_capacity_bytes_per_second"] = json!(2_500_000u64);
        p["issued_at"] = json!(NOW - 120);
        p["expires_at"] = json!(NOW + 1800);
    });
    let dns_fresh = signed_gossip(1, "wss://tokyo.example/v2/ws", Purpose::Gossip, |p| {
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:tokyo.example:3478"]);
        p["public_capacity_bytes_per_second"] = json!(6_250_000u64);
        p["issued_at"] = json!(NOW - 10);
        p["expires_at"] = json!(NOW + 7200);
    });
    let ipv6_stun_only = signed_gossip(
        3,
        "wss://[2606:4700:4700::1111]/sub/v2/ws",
        Purpose::Gossip,
        |p| {
            p["services"] = json!({ "relay": false, "stun": true });
            p["public_relay"] = json!({ "state": "unavailable" });
            p["stun"] = json!(["stun:[2606:4700:4700::1111]:3478"]);
            p["public_capacity_bytes_per_second"] = Value::Null;
        },
    );

    let snapshot = aggregate(
        vec![
            SeedSample {
                seed: SeedTarget {
                    alias: "us1".into(),
                    relay: "https://us1.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(
                    serde_json::to_vec(&vec![&dns_old, &ipv6_stun_only]).unwrap(),
                ),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "cn1".into(),
                    relay: "https://cn1.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![&dns_fresh]).unwrap()),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "eu1".into(),
                    relay: "https://eu1.example".into(),
                },
                outcome: SeedFetchOutcome::Unreachable,
            },
        ],
        3,
        NOW,
    );

    assert_eq!(snapshot.sampled_at, NOW);
    assert_eq!(snapshot.total_seed_count, 3);
    assert_eq!(snapshot.seeds[0].status, SeedStatus::Ok);
    assert_eq!(snapshot.seeds[2].status, SeedStatus::Unreachable);
    assert_eq!(snapshot.peers.len(), 2);

    let first = &snapshot.peers[0];
    assert_eq!(first.relay, "https://tokyo.example");
    assert!(!first.ip_literal);
    assert_eq!(first.capacity_mbps, Some(50));
    assert_eq!(first.observed_by, vec!["cn1", "us1"]);
    assert_eq!(first.roles, vec![Role::Relay, Role::Stun]);
    assert_eq!(first.stun, vec!["stun:tokyo.example:3478"]);

    let second = &snapshot.peers[1];
    assert_eq!(second.relay, "https://[2606:4700:4700::1111]/sub");
    assert!(second.ip_literal);
    assert_eq!(second.roles, vec![Role::Stun]);
    assert_eq!(second.public_relay, PublicRelay::Unavailable);
    assert_eq!(second.capacity_mbps, None);
}

#[test]
fn aggregate_accepts_ipv4_literal_and_sanitizes_unverified_hints() {
    let ipv4_peer = signed_gossip(2, "wss://1.1.1.1:8443/v2/ws", Purpose::Gossip, |p| {
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:1.1.1.1:3478"]);
        p["zone"] = json!("");
        p["region"] = json!("bad\ncontrol");
        p["operator"] = json!("x".repeat(MAX_HINT_BYTES + 1));
        p["provider"] = json!("  hetzner  ");
        p["public_capacity_bytes_per_second"] = json!(3_125_000u64);
    });

    let snapshot = aggregate(
        vec![SeedSample {
            seed: SeedTarget {
                alias: "cn1".into(),
                relay: "https://cn1.example".into(),
            },
            outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![&ipv4_peer]).unwrap()),
        }],
        1,
        NOW,
    );

    assert_eq!(snapshot.peers.len(), 1);
    let peer = &snapshot.peers[0];
    assert_eq!(peer.relay, "https://1.1.1.1:8443");
    assert!(peer.ip_literal);
    assert_eq!(peer.capacity_mbps, Some(25));
    assert_eq!(peer.zone, None);
    assert_eq!(peer.region, None);
    assert_eq!(peer.operator, None);
    assert_eq!(peer.provider.as_deref(), Some("hetzner"));
}

#[test]
fn aggregate_rejects_live_domain_official_expired_nonpublic_and_invalid_samples() {
    let live_signed = signed_gossip(10, "wss://live.example/v2/ws", Purpose::Live, |_| {});
    let official = signed_gossip(11, "wss://off.example/v2/ws", Purpose::Gossip, |p| {
        p["authority"] = json!({ "url": "https://api.example", "issuer": "abc" });
    });
    let disabled = signed_gossip(12, "wss://dis.example/v2/ws", Purpose::Gossip, |p| {
        p["public_relay"] = json!({ "state": "disabled" });
    });
    let expired = signed_gossip(13, "wss://exp.example/v2/ws", Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 100);
        p["expires_at"] = json!(NOW);
    });
    let private_ip = signed_gossip(14, "wss://10.0.0.5/v2/ws", Purpose::Gossip, |_| {});
    let doc_ip = signed_gossip(15, "wss://203.0.113.10/v2/ws", Purpose::Gossip, |_| {});
    let local_dns = signed_gossip(16, "wss://relay.localhost/v2/ws", Purpose::Gossip, |_| {});
    let stun_mismatch = signed_gossip(17, "wss://good.example/v2/ws", Purpose::Gossip, |p| {
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:evil.example:3478"]);
    });

    let bad_batch = serde_json::to_vec(&vec![
        live_signed,
        official,
        disabled,
        expired,
        private_ip,
        doc_ip,
        local_dns,
        stun_mismatch,
    ])
    .unwrap();
    let too_many = serde_json::to_vec(
        &(0..=MAX_SAMPLE_PEERS)
            .map(|i| {
                signed_gossip(
                    u8::try_from(20 + i).unwrap(),
                    &format!("wss://n{i}.example/v2/ws"),
                    Purpose::Gossip,
                    |_| {},
                )
            })
            .collect::<Vec<_>>(),
    )
    .unwrap();

    let snapshot = aggregate(
        vec![
            SeedSample {
                seed: SeedTarget {
                    alias: "s1".into(),
                    relay: "https://s1.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(bad_batch),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "s2".into(),
                    relay: "https://s2.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(b"not-json".to_vec()),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "s3".into(),
                    relay: "https://s3.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(too_many),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "s4".into(),
                    relay: "https://s4.example".into(),
                },
                outcome: SeedFetchOutcome::InvalidResponse,
            },
        ],
        4,
        NOW,
    );

    assert_eq!(snapshot.peers, Vec::new());
    assert_eq!(snapshot.seeds[0].status, SeedStatus::Ok);
    assert_eq!(snapshot.seeds[0].sample_count, 8);
    assert_eq!(snapshot.seeds[0].valid_count, 0);
    assert_eq!(snapshot.seeds[0].rejected_count, 8);
    assert_eq!(snapshot.seeds[1].status, SeedStatus::InvalidResponse);
    assert_eq!(snapshot.seeds[2].status, SeedStatus::InvalidResponse);
    assert_eq!(snapshot.seeds[3].status, SeedStatus::InvalidResponse);
}

#[test]
fn aggregate_prefers_newer_key_rotation_on_same_endpoint() {
    let old_key = signed_gossip(30, "wss://rotated.example/v2/ws", Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 200);
        p["expires_at"] = json!(NOW + 1000);
    });
    let new_key = signed_gossip(31, "wss://rotated.example/v2/ws", Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 10);
        p["expires_at"] = json!(NOW + 2000);
    });
    let (_, expected_key, _) = keypair(31);

    let snapshot = aggregate(
        vec![
            SeedSample {
                seed: SeedTarget {
                    alias: "s1".into(),
                    relay: "https://s1.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![old_key]).unwrap()),
            },
            SeedSample {
                seed: SeedTarget {
                    alias: "s2".into(),
                    relay: "https://s2.example".into(),
                },
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![new_key]).unwrap()),
            },
        ],
        2,
        NOW,
    );

    assert_eq!(snapshot.peers.len(), 1);
    assert_eq!(snapshot.peers[0].node_key, expected_key);
    assert_eq!(snapshot.peers[0].observed_by, vec!["s2"]);
}
