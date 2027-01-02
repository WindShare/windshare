use super::*;
use crate::{
    Endpoint,
    node::{Settings, now},
};
use windshare_relay_access::{Attribution, build::NodeBuild};
use windshare_relay_core::identifiers::ShareId;

fn verify_envelope(bytes: &[u8], identity: &Identity) -> serde_json::Value {
    let body: serde_json::Value = serde_json::from_slice(bytes).unwrap();
    let payload = URL_SAFE_NO_PAD
        .decode(body["descriptor"].as_str().unwrap())
        .unwrap();
    let signature = URL_SAFE_NO_PAD
        .decode(body["signature"].as_str().unwrap())
        .unwrap();
    let mut signed = payload.clone();
    signed.extend_from_slice(&signature);
    let key = identity.key().verifying_key().to_bytes();
    let verified = trust::verify(Purpose::Live.domain(), &signed, &key).unwrap();
    assert_eq!(verified, payload.as_slice());
    serde_json::from_slice(&payload).unwrap()
}

#[test]
fn pairing_hint_is_scoped_to_the_native_mount_outside_signed_relay_authority() {
    let identity = Identity::generate().unwrap();
    let node = Runtime::default();
    node.identify(identity.clone()).unwrap();
    for (mount, key) in [("", "/"), ("/Team", "/Team")] {
        let endpoint = Endpoint::parse(&format!("wss://node.example{mount}/v2/ws")).unwrap();
        let body = node.descriptor(&endpoint).unwrap();
        let document: serde_json::Value = serde_json::from_slice(&body).unwrap();
        assert_eq!(
            document["pairing"],
            serde_json::json!({ (key): format!("{mount}/v2/pairing") })
        );
        assert!(verify_envelope(&body, &identity).get("pairing").is_none());
    }
}

#[test]
fn identify_installs_once_and_rejects_replacement() {
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let first = Identity::generate().unwrap();
    let second = Identity::generate().unwrap();
    let node = Runtime::default();

    assert!(node.descriptor(&endpoint).is_err());
    node.identify(first.clone()).unwrap();
    let error = node.identify(second).unwrap_err();
    assert!(error.to_string().contains("already installed"), "{error}");

    let body = node.descriptor(&endpoint).unwrap();
    let descriptor = verify_envelope(&body, &first);
    assert_eq!(descriptor["node_id"], first.id());
}

#[tokio::test]
#[expect(
    clippy::await_holding_lock,
    reason = "intentionally held across await to prove the unbudgeted fast path skips Runtime::state"
)]
async fn services_and_unbudgeted_admission_checks_do_not_lock_runtime_state() {
    let node = Runtime::default();
    let share = ShareId::new([9; 12]).unwrap();

    let state = node.state.lock().unwrap();
    assert_eq!(
        node.services(),
        Services {
            relay: true,
            stun: true,
        }
    );
    assert!(!node.public_budget_refuses_attribution(Attribution::Anonymous));
    assert!(!node.public_budget_refuses(share, None).await.unwrap());
    drop(state);

    node.update(
        Settings {
            services: Services {
                relay: false,
                stun: false,
            },
            ..Settings::default()
        },
        now(),
    )
    .unwrap();

    let state = node.state.lock().unwrap();
    assert_eq!(
        node.services(),
        Services {
            relay: false,
            stun: false,
        }
    );
    drop(state);
}

#[tokio::test]
async fn discovery_derives_stun_from_bound_ports_and_omits_absent_listeners() {
    use crate::stun;
    let ep = Endpoint::parse("wss://[2606:4700:4700::1111]/v2/ws").unwrap();
    let identity = Identity::generate().unwrap();
    for enabled in [true, false] {
        let runtime = Runtime::default();
        runtime.identify(identity.clone()).unwrap();
        let service = stun::Service::bind_with_node(
            stun::Config {
                udp_addresses: if enabled {
                    vec!["127.0.0.1:0".parse().unwrap()]
                } else {
                    Vec::new()
                },
                admin_address: None,
                ..stun::Config::default()
            },
            runtime.clone(),
        )
        .unwrap();
        let d = verify_envelope(&runtime.descriptor(&ep).unwrap(), &identity);
        assert_eq!(d["services"]["stun"], enabled);
        let expected: Vec<_> = service
            .udp_addresses()
            .iter()
            .map(|addr| format!("stun:[2606:4700:4700::1111]:{}", addr.port()))
            .collect();
        assert_eq!(d["stun"], serde_json::json!(expected));
    }
}

#[test]
fn live_reuses_one_response_per_second_only_for_the_current_endpoint_and_revision() {
    use std::{sync::mpsc, time::Duration};
    let node = Runtime::default();
    let identity = Identity::generate().unwrap();
    node.identify(identity.clone()).unwrap();
    let ep = Endpoint::parse("wss://first.example/v2/ws").unwrap();
    let other = Endpoint::parse("wss://other.example/v2/ws").unwrap();
    let issued = now();
    let first = node.live_descriptor(&ep, || issued).unwrap();
    std::thread::scope(|scope| {
        // Release the ledger even on regression so a lock dependency fails the test promptly.
        let state = node.state.lock().unwrap();
        let (send, receive) = mpsc::channel();
        let reader = node.clone();
        let endpoint = &ep;
        scope.spawn(move || {
            let _ = send.send(reader.live_descriptor(endpoint, || issued));
        });
        let hit = receive.recv_timeout(Duration::from_secs(2));
        drop(state);
        let cached = hit.unwrap().unwrap();
        assert_eq!(cached.as_ptr(), first.as_ptr());
    });

    node.report_stun_ports(std::iter::once(3478)).unwrap();
    let read = |endpoint, time| {
        verify_envelope(&node.live_descriptor(endpoint, || time).unwrap(), &identity)
    };
    assert_eq!(read(&ep, issued)["stun"][0], "stun:first.example:3478");
    assert_eq!(read(&other, issued)["relay_endpoint"], other.as_str());
    assert_eq!(read(&other, issued + 1)["issued_at"], issued + 1);
}

#[test]
fn live_observes_authority_and_login_changes_within_the_same_second() {
    use crate::node::{
        access::{AuthorityState, TrustedIssuer},
        usage::Authority,
    };
    use windshare_relay_access::{
        trust::Generation,
        usage::{Admission, NodePolicy},
    };

    let root = SigningKey::from_bytes(&[41; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        key: SigningKey::from_bytes(&[42; 32]).verifying_key().to_bytes(),
        number: 1,
        not_before: 1,
        expires_at: 3600,
    };
    let issuer = URL_SAFE_NO_PAD.encode(generation.issuer);
    let mut settings = Settings {
        authority: Some(Authority {
            url: "https://service.example".into(),
            issuer: issuer.clone(),
        }),
        ..Settings::default()
    };
    settings.access.trusted_issuers.push(TrustedIssuer {
        root: issuer,
        certificate: URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap()),
    });
    let ep = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let dir = tempfile::tempdir().unwrap();
    let store = crate::Database::open(&dir.path().join("node.sqlite"), ep.identity).unwrap();
    let node = Runtime::default();
    let identity = Identity::generate().unwrap();
    node.identify(identity.clone()).unwrap();
    node.configure(settings, store.clone()).unwrap();
    node.open_console(&ep, &store).unwrap();

    let publish = |version, admission, anonymous| {
        node.access
            .apply_authority(AuthorityState {
                generation,
                policy: Some(NodePolicy {
                    version,
                    admission,
                    anonymous,
                }),
            })
            .unwrap();
    };
    let read = || verify_envelope(&node.live_descriptor(&ep, || 10).unwrap(), &identity);
    assert_eq!(read()["public_relay"]["state"], "unavailable");
    publish(1, Admission::Accepting, true);
    assert_eq!(read()["public_relay"]["anonymous"], true);
    publish(2, Admission::Accepting, false);
    let account_only = read();
    assert_eq!(account_only["public_relay"]["anonymous"], false);
    assert!(account_only["account_login_page"].is_null());
    node.access.observe_device_login(generation.issuer, true);
    assert_eq!(
        read()["account_login_page"],
        "https://service.example/device"
    );
    node.access.observe_device_login(generation.issuer, false);
    assert!(read()["account_login_page"].is_null());
    publish(3, Admission::Draining, false);
    assert_eq!(read()["public_relay"]["state"], "unavailable");
}

#[test]
fn gossip_publishes_only_the_public_version_and_live_omits_it() {
    const COMMIT: &str = "0123456789abcdef0123456789abcdef01234567";
    let endpoint = Endpoint::parse("wss://peer.example/v2/ws").unwrap();
    let identity = Identity::generate().unwrap();
    let issued = now();
    for (release, dirty, expected) in [(Some("v0.1.7"), false, "v0.1.7"), (None, true, "01234567")]
    {
        let node = Runtime::default();
        node.identify(identity.clone()).unwrap();
        node.report_stun_ports(std::iter::once(3478)).unwrap();
        let gossip = || {
            let GossipDescriptor::Advertise(envelope) =
                node.gossip_descriptor_at(&endpoint, issued).unwrap()
            else {
                panic!("expected community advertisement");
            };
            let (_, bytes) = envelope
                .verify_with_payload(Purpose::Gossip, issued.unsigned_abs())
                .unwrap();
            serde_json::from_slice::<serde_json::Value>(&bytes).unwrap()
        };
        let mut expected_payload = gossip();
        assert!(expected_payload.get("software_version").is_none());
        node.set_build(NodeBuild::from_parts(release, COMMIT, dirty).unwrap())
            .unwrap();
        expected_payload["software_version"] = serde_json::json!(expected);
        assert_eq!(gossip(), expected_payload);
        let live = verify_envelope(&node.descriptor(&endpoint).unwrap(), &identity);
        assert!(live.get("software_version").is_none());
        assert!(live.get("build").is_none());
    }
}

#[test]
fn version_yields_to_discovery_at_the_envelope_size_limit() {
    let endpoint = Endpoint::parse("wss://peer.example/v2/ws").unwrap();
    let node = Runtime::default();
    node.identify(Identity::generate().unwrap()).unwrap();
    node.report_stun_ports(std::iter::once(3478)).unwrap();
    let timestamp = now();
    let mut snapshot = node.descriptor_snapshot(timestamp, &endpoint).unwrap();
    let issued = timestamp.unsigned_abs();
    let sign = |snapshot: &DescriptorSnapshot| {
        node.sign_envelope(&endpoint, Purpose::Gossip, issued, snapshot)
            .unwrap()
    };
    let (_, bytes) = sign(&snapshot)
        .verify_with_payload(Purpose::Gossip, issued)
        .unwrap();
    snapshot
        .provider
        .push_str(&"x".repeat(MAX_PAYLOAD_BYTES - bytes.len()));
    let original = sign(&snapshot);
    let (_, bytes) = original
        .verify_with_payload(Purpose::Gossip, issued)
        .unwrap();
    assert_eq!(bytes.len(), MAX_PAYLOAD_BYTES);
    node.set_build(
        NodeBuild::from_parts(None, "0123456789abcdef0123456789abcdef01234567", false).unwrap(),
    )
    .unwrap();
    assert_eq!(sign(&snapshot), original);
}

#[test]
fn gossip_descriptor_caches_without_locking_state_and_invalidates_immediately() {
    use crate::Database;
    use crate::node::contribution::Policy;
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://cache.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let node = Runtime::default();
    node.identify(identity).unwrap();
    node.configure(Settings::default(), store).unwrap();

    let t0 = now();
    let GossipDescriptor::Advertise(first) = node.gossip_descriptor_at(&endpoint, t0).unwrap()
    else {
        panic!("expected advertised gossip descriptor");
    };

    // Steady-state cache hits must neither lock Runtime::state nor re-sign the envelope.
    let state_guard = node.state.lock().unwrap();
    let GossipDescriptor::Advertise(cached) =
        node.gossip_descriptor_at(&endpoint, t0 + 10).unwrap()
    else {
        panic!("expected cached gossip descriptor");
    };
    assert_eq!(cached, first);
    drop(state_guard);

    // After GOSSIP_CACHE_TTL elapses, the node mints a fresher issued_at.
    let GossipDescriptor::Advertise(refreshed) = node
        .gossip_descriptor_at(&endpoint, t0 + i64::try_from(GOSSIP_CACHE_TTL).unwrap())
        .unwrap()
    else {
        panic!("expected refreshed gossip descriptor");
    };
    assert_ne!(refreshed.descriptor, first.descriptor);
    assert_ne!(refreshed.signature, first.signature);

    // Disabling contribution invalidates the cache immediately without waiting for TTL.
    node.set_contribution(
        Policy {
            enabled: false,
            ..Policy::default()
        },
        t0 + 10,
    )
    .unwrap();
    assert!(matches!(
        node.gossip_descriptor_at(&endpoint, t0 + 11).unwrap(),
        GossipDescriptor::OptedOut
    ));
    // OptedOut is also cached so official seeds / opted-out nodes skip Runtime::state on GET.
    let state_guard = node.state.lock().unwrap();
    assert!(matches!(
        node.gossip_descriptor_at(&endpoint, t0 + 12).unwrap(),
        GossipDescriptor::OptedOut
    ));
    drop(state_guard);

    // Reporting STUN ports invalidates the cached envelope immediately.
    node.set_contribution(Policy::default(), t0 + 12).unwrap();
    let GossipDescriptor::Advertise(before_stun) =
        node.gossip_descriptor_at(&endpoint, t0 + 12).unwrap()
    else {
        panic!("expected re-enabled gossip descriptor");
    };
    node.report_stun_ports(std::iter::once(3478)).unwrap();
    let GossipDescriptor::Advertise(after_stun) =
        node.gossip_descriptor_at(&endpoint, t0 + 12).unwrap()
    else {
        panic!("expected updated STUN gossip descriptor");
    };
    assert_ne!(after_stun.descriptor, before_stun.descriptor);
}

#[test]
fn descriptor_caches_invalidate_on_budget_exhaustion_and_rollover_boundary() {
    use crate::Database;
    use crate::node::{WriteOrigin, budget::WriteAttempt};
    use std::task::Poll;

    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://budget.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let node = Runtime::default();
    let identity = Identity::generate().unwrap();
    node.identify(identity.clone()).unwrap();
    let settings = Settings {
        services: Services {
            relay: true,
            stun: false,
        },
        ..Settings::default()
    };
    node.configure(settings, store).unwrap();
    let t0 = now();
    node.set_contribution(
        crate::node::contribution::Policy {
            enabled: true,
            daily_bytes: Some(64),
            ..Default::default()
        },
        t0,
    )
    .unwrap();

    let live = |time| {
        verify_envelope(
            &node.live_descriptor(&endpoint, || time).unwrap(),
            &identity,
        )
    };
    assert_eq!(live(t0)["public_relay"]["state"], "enabled");
    assert!(matches!(
        node.gossip_descriptor_at(&endpoint, t0).unwrap(),
        GossipDescriptor::Advertise(_)
    ));

    // Exhausting the daily public budget must immediately switch gossip to ObserverOnly.
    let origin = WriteOrigin::test_public();
    node.refill_budgets(&origin, 64, t0).unwrap();
    let WriteAttempt::Socket(Poll::Ready(Ok(64))) = node
        .write_egress(node.epoch(), &origin, 64, t0, |len| Poll::Ready(Ok(len)))
        .unwrap()
    else {
        panic!("expected 64-byte write");
    };
    assert_eq!(live(t0)["public_relay"]["state"], "budget_exhausted");
    assert!(matches!(
        node.gossip_descriptor_at(&endpoint, t0 + 1).unwrap(),
        GossipDescriptor::ObserverOnly
    ));

    // Crossing the UTC rollover boundary must not serve the stale exhausted ObserverOnly state.
    let next_day = node.next_rollover.load(Ordering::Acquire);
    assert_eq!(live(next_day)["public_relay"]["state"], "enabled");
    assert!(matches!(
        node.gossip_descriptor_at(&endpoint, next_day).unwrap(),
        GossipDescriptor::Advertise(_)
    ));
}
