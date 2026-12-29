use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as B64};
use ed25519_dalek::{Signer, SigningKey};
use serde_json::{Value, json};
use windshare_relay_access::descriptor::{DESCRIPTOR_VERSION, NODE_PLATFORM_NATIVE, node_identity};

const NOW: u64 = 1_800_000_000;

fn keypair(seed: u8) -> (SigningKey, String, String) {
    let signing = SigningKey::from_bytes(&[seed; 32]);
    let verifying = signing.verifying_key().to_bytes();
    (signing, B64.encode(verifying), node_identity(&verifying))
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
    heartbeat: SeedHeartbeat,
) -> SeedCandidate {
    SeedCandidate {
        alias: alias.to_owned(),
        relay: relay.to_owned(),
        state,
        heartbeat,
    }
}

fn target(alias: &str, relay: &str) -> SeedTarget {
    SeedTarget {
        alias: alias.to_owned(),
        relay: relay.to_owned(),
        heartbeat: SeedHeartbeat::Fresh,
    }
}

#[test]
fn select_seeds_ranks_healthy_active_first_bounds_count_and_varies_with_seed() {
    let mut candidates = vec![
        seed_candidate(
            "off",
            "https://off.example",
            NodeState::Disabled,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "bad",
            "http://bad.example",
            NodeState::Active,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "stale-a",
            "https://stale.example",
            NodeState::Active,
            SeedHeartbeat::Stale,
        ),
        seed_candidate(
            "fresh-d",
            "https://drain.example",
            NodeState::Draining,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "fresh-c",
            "https://canary.example",
            NodeState::Canary,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "new-a",
            "https://new.example",
            NodeState::Active,
            SeedHeartbeat::Unreported,
        ),
        seed_candidate(
            "fresh-b",
            "https://b.example",
            NodeState::Active,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "fresh-a",
            "https://a.example",
            NodeState::Active,
            SeedHeartbeat::Fresh,
        ),
        seed_candidate(
            "dup-stale",
            "https://a.example",
            NodeState::Active,
            SeedHeartbeat::Stale,
        ),
    ];
    for i in 0..14 {
        candidates.push(seed_candidate(
            &format!("extra-{i:02}"),
            &format!("https://extra-{i}.example"),
            NodeState::Active,
            SeedHeartbeat::Fresh,
        ));
    }

    let (first, total) = select_seeds(&candidates, 1);
    let (second, _) = select_seeds(&candidates, 2);
    assert_eq!(total, 20);
    assert_eq!(first.len(), MAX_SEED_QUERIES);
    assert!(
        first
            .iter()
            .all(|s| s.alias != "off" && s.alias != "bad" && s.alias != "stale-a")
    );
    // Selected seeds are returned in stable alphabetical order for UI presentation.
    assert!(first.windows(2).all(|pair| pair[0].alias < pair[1].alias));
    // Distinct sample seeds cover different subsets of equal-tier active seeds.
    assert_ne!(first, second);
    // Dedup keeps the healthier candidate when two entries share an origin.
    let small_dup = vec![
        seed_candidate(
            "stale-first",
            "https://same.example",
            NodeState::Active,
            SeedHeartbeat::Stale,
        ),
        seed_candidate(
            "fresh-second",
            "https://same.example",
            NodeState::Active,
            SeedHeartbeat::Fresh,
        ),
    ];
    let (deduped, dedup_total) = select_seeds(&small_dup, 0);
    assert_eq!(dedup_total, 1);
    assert_eq!(deduped[0].alias, "fresh-second");
    assert_eq!(deduped[0].heartbeat, SeedHeartbeat::Fresh);
}

#[test]
fn stale_seeds_use_tighter_sample_timeout_than_healthy_seeds() {
    assert_eq!(
        sample_timeout_ms(SeedHeartbeat::Fresh),
        COMMUNITY_SAMPLE_TIMEOUT_MS
    );
    assert_eq!(
        sample_timeout_ms(SeedHeartbeat::Unreported),
        COMMUNITY_SAMPLE_TIMEOUT_MS
    );
    assert_eq!(
        sample_timeout_ms(SeedHeartbeat::Stale),
        STALE_SEED_SAMPLE_TIMEOUT_MS
    );
    const {
        assert!(STALE_SEED_SAMPLE_TIMEOUT_MS < COMMUNITY_SAMPLE_TIMEOUT_MS);
    };

    let (selected, total) = select_seeds(
        &[seed_candidate(
            "stale-one",
            "https://stale-one.example",
            NodeState::Active,
            SeedHeartbeat::Stale,
        )],
        0,
    );
    assert_eq!(total, 1);
    assert_eq!(selected[0].heartbeat, SeedHeartbeat::Stale);
}

#[test]
fn aggregate_merges_observers_keeps_fresher_descriptor_and_ranks_peers() {
    let dns_old = signed_gossip(1, "wss://tokyo.example/v2/ws", Purpose::Gossip, |p| {
        p["software_version"] = json!("01234567");
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:tokyo.example:3478"]);
        p["public_capacity_bytes_per_second"] = json!(2_500_000u64);
        p["issued_at"] = json!(NOW - 120);
        p["expires_at"] = json!(NOW + 1800);
    });
    let dns_fresh = signed_gossip(1, "wss://tokyo.example/v2/ws", Purpose::Gossip, |p| {
        p["software_version"] = json!("v0.1.7");
        p["services"] = json!({ "relay": true, "stun": true });
        p["stun"] = json!(["stun:tokyo.example:3478"]);
        p["public_capacity_bytes_per_second"] = json!(6_250_000u64);
        p["issued_at"] = json!(NOW - 10);
        p["expires_at"] = json!(NOW + 7200);
    });
    let inflated_capacity = signed_gossip(2, "wss://single.example/v2/ws", Purpose::Gossip, |p| {
        p["software_version"] = json!("89abcdef");
        p["public_capacity_bytes_per_second"] = json!(500_000_000_000u64);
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
                seed: target("us1", "https://us1.example"),
                outcome: SeedFetchOutcome::Ok(
                    serde_json::to_vec(&vec![&dns_old, &inflated_capacity, &ipv6_stun_only])
                        .unwrap(),
                ),
            },
            SeedSample {
                seed: target("cn1", "https://cn1.example"),
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![&dns_fresh]).unwrap()),
            },
            SeedSample {
                seed: target("eu1", "https://eu1.example"),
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
    assert_eq!(snapshot.peers.len(), 3);

    // Cross-seed consensus beats single-seed inflated self-reported capacity.
    let first = &snapshot.peers[0];
    assert_eq!(first.relay, "https://tokyo.example");
    assert!(!first.ip_literal);
    assert_eq!(first.capacity_mbps, Some(50));
    assert_eq!(json!(first)["software_version"], "v0.1.7");
    assert_eq!(first.observed_by, vec!["cn1", "us1"]);
    assert_eq!(first.roles, vec![Role::Relay, Role::Stun]);
    assert_eq!(first.stun, vec!["stun:tokyo.example:3478"]);

    assert_eq!(snapshot.peers[1].relay, "https://single.example");
    assert_eq!(json!(snapshot.peers[1])["software_version"], "89abcdef");
    assert_eq!(snapshot.peers[1].observed_by, vec!["us1"]);

    let third = &snapshot.peers[2];
    assert_eq!(third.relay, "https://[2606:4700:4700::1111]/sub");
    assert!(third.ip_literal);
    assert_eq!(third.roles, vec![Role::Stun]);
    assert_eq!(third.public_relay, PublicRelay::Unavailable);
    assert_eq!(third.capacity_mbps, None);
    assert!(json!(third).get("software_version").is_none());
}

#[test]
fn invalid_version_hints_never_remove_a_peer_or_count_as_rejections() {
    let hints = [
        json!({ "channel": "stable" }),
        json!("0123456789abcdef0123456789abcdef01234567"),
        json!("0123ABCD"),
        json!("v1.0.0-dirty"),
    ];
    let endpoint = "wss://peer.example/v2/ws";
    let peers: Vec<_> = (1u8..)
        .zip(hints)
        .map(|(seed, hint)| {
            signed_gossip(seed, endpoint, Purpose::Gossip, |p| {
                p["software_version"] = hint;
            })
        })
        .collect();
    // A newer observation without a usable version must not inherit a stale release.
    let previous = signed_gossip(1, endpoint, Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 120);
        p["software_version"] = json!("v0.1.6");
    });
    let snapshot = aggregate(
        vec![
            SeedSample {
                seed: target("us1", "https://us1.example"),
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&[previous]).unwrap()),
            },
            SeedSample {
                seed: target("cn1", "https://cn1.example"),
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&peers).unwrap()),
            },
        ],
        2,
        NOW,
    );
    assert_eq!(snapshot.seeds[1].valid_count, peers.len());
    assert_eq!(snapshot.seeds[1].rejected_count, 0);
    assert_eq!(snapshot.peers.len(), peers.len());
    assert!(
        snapshot
            .peers
            .iter()
            .all(|peer| peer.software_version.is_none())
    );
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
            seed: target("cn1", "https://cn1.example"),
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
                seed: target("s1", "https://s1.example"),
                outcome: SeedFetchOutcome::Ok(bad_batch),
            },
            SeedSample {
                seed: target("s2", "https://s2.example"),
                outcome: SeedFetchOutcome::Ok(b"not-json".to_vec()),
            },
            SeedSample {
                seed: target("s3", "https://s3.example"),
                outcome: SeedFetchOutcome::Ok(too_many),
            },
            SeedSample {
                seed: target("s4", "https://s4.example"),
                outcome: SeedFetchOutcome::InvalidResponse,
            },
        ],
        4,
        NOW,
    );

    assert_eq!(snapshot.peers, Vec::new());
    assert_eq!(snapshot.seeds[0].status, SeedStatus::Ok);
    assert_eq!(snapshot.seeds[0].valid_count, 0);
    assert_eq!(snapshot.seeds[0].rejected_count, 8);
    assert_eq!(snapshot.seeds[1].status, SeedStatus::InvalidResponse);
    assert_eq!(snapshot.seeds[1].rejected_count, 0);
    assert_eq!(snapshot.seeds[2].status, SeedStatus::InvalidResponse);
    assert_eq!(snapshot.seeds[2].rejected_count, 0);
    assert_eq!(snapshot.seeds[3].status, SeedStatus::InvalidResponse);
    assert_eq!(snapshot.seeds[3].rejected_count, 0);
}

#[test]
fn aggregate_keys_by_node_key_so_rotations_and_duplicate_seed_entries_stay_consistent() {
    let old_key = signed_gossip(30, "wss://rotated.example/v2/ws", Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 200);
        p["expires_at"] = json!(NOW + 1000);
    });
    let new_key = signed_gossip(31, "wss://rotated.example/v2/ws", Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW - 10);
        p["expires_at"] = json!(NOW + 2000);
    });
    let (_, old_pub, _) = keypair(30);
    let (_, new_pub, _) = keypair(31);

    let snapshot = aggregate(
        vec![
            SeedSample {
                seed: target("s1", "https://s1.example"),
                // Duplicate node_key within one seed counts once as valid and once as rejected.
                outcome: SeedFetchOutcome::Ok(
                    serde_json::to_vec(&vec![&old_key, &old_key]).unwrap(),
                ),
            },
            SeedSample {
                seed: target("s2", "https://s2.example"),
                outcome: SeedFetchOutcome::Ok(serde_json::to_vec(&vec![&new_key]).unwrap()),
            },
        ],
        2,
        NOW,
    );

    assert_eq!(snapshot.peers.len(), 2);
    assert_eq!(snapshot.seeds[0].valid_count, 1);
    assert_eq!(snapshot.seeds[0].rejected_count, 1);
    assert_eq!(snapshot.seeds[1].valid_count, 1);

    // Every seed's valid_count equals the number of peers observed by that seed.
    for seed in &snapshot.seeds {
        let matching = snapshot
            .peers
            .iter()
            .filter(|peer| peer.observed_by.contains(&seed.alias))
            .count();
        assert_eq!(matching, seed.valid_count, "seed {}", seed.alias);
    }

    let keys: BTreeSet<&str> = snapshot.peers.iter().map(|p| p.node_key.as_str()).collect();
    assert!(keys.contains(old_pub.as_str()));
    assert!(keys.contains(new_pub.as_str()));
}

#[test]
fn aggregate_caches_identical_signed_envelopes_across_seeds() {
    let shared_valid = signed_gossip(40, "wss://shared.example/v2/ws", Purpose::Gossip, |_| {});
    let shared_invalid = signed_gossip(41, "wss://live.example/v2/ws", Purpose::Live, |_| {});
    let oversized = json!({
        "version": DESCRIPTOR_VERSION,
        "descriptor": "A".repeat(MAX_DESCRIPTOR_BYTES),
        "signature": "B".repeat(86),
    });
    let batch = serde_json::to_vec(&vec![&shared_valid, &shared_invalid, &oversized]).unwrap();

    let samples: Vec<SeedSample> = (0..MAX_SEED_QUERIES)
        .map(|index| SeedSample {
            seed: target(
                &format!("seed-{index:02}"),
                &format!("https://seed-{index:02}.example"),
            ),
            outcome: SeedFetchOutcome::Ok(batch.clone()),
        })
        .collect();

    let (snapshot, verifications, hits) = aggregate_with_stats(samples, MAX_SEED_QUERIES, NOW);
    // Two distinct in-bounds envelopes across 12 seeds verify twice and reuse 22 cached outcomes;
    // oversized envelopes short-circuit before hashing or entering the verification cache.
    assert_eq!(verifications, 2);
    assert_eq!(hits, (MAX_SEED_QUERIES - 1) * 2);
    assert_eq!(snapshot.peers.len(), 1);
    assert_eq!(snapshot.peers[0].observed_by.len(), MAX_SEED_QUERIES);
    assert!(
        snapshot
            .seeds
            .iter()
            .all(|seed| seed.valid_count == 1 && seed.rejected_count == 2)
    );
}
